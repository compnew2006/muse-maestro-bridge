package protocol

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestJoinEnvelopeSealsInviteSecretToMaestro(t *testing.T) {
	maestro, err := GenerateIdentity("maestro", RoleMaestro)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := GenerateIdentity("worker-a", RoleWorker)
	if err != nil {
		t.Fatal(err)
	}
	secret := "mbr_invite_test-secret-value"
	env, err := NewJoinEnvelope(worker, maestro.Public(), secret, "skill-1",
		[]string{"go", "review"}, "join-1", "join-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	wire, err := Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte(secret)) {
		t.Fatal("invite secret travels in plaintext on the wire")
	}
	payload, err := OpenJoin(env, maestro)
	if err != nil {
		t.Fatal(err)
	}
	if payload.InviteSecret != secret || payload.Identity.Member != "worker-a" ||
		payload.SkillVersion != "skill-1" || len(payload.Capabilities) != 2 {
		t.Fatalf("join payload mismatch: %+v", payload)
	}
	if payload.Fingerprint != worker.Fingerprint() {
		t.Fatal("join fingerprint mismatch")
	}
}

func TestOpenJoinRejectsWrongMaestroAndTampering(t *testing.T) {
	maestro, _ := GenerateIdentity("maestro", RoleMaestro)
	other, _ := GenerateIdentity("maestro", RoleMaestro)
	worker, _ := GenerateIdentity("worker-a", RoleWorker)
	env, err := NewJoinEnvelope(worker, maestro.Public(), "mbr_invite_x", "", nil,
		"join-1", "join-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJoin(env, other); err == nil {
		t.Fatal("a different maestro identity opened the join envelope")
	}
	tampered := env
	tampered.Payload = append([]byte(nil), env.Payload...)
	tampered.Payload[0] ^= 0xff
	if _, err := OpenJoin(tampered, maestro); err == nil {
		t.Fatal("tampered join envelope opened")
	}
	plain, err := NewAnnounceEnvelope(worker, "maestro", "a-1", "a-1", "", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJoin(plain, maestro); err == nil {
		t.Fatal("plaintext announce accepted as join")
	}
}

func TestHeartbeatPayloadRoundTrip(t *testing.T) {
	maestro, _ := GenerateIdentity("maestro", RoleMaestro)
	worker, _ := GenerateIdentity("worker-a", RoleWorker)
	env, err := NewHeartbeatEnvelope(worker, maestro.Public(),
		HeartbeatPayload{SkillVersion: "skill-2", AckedIDs: []string{"m-1", "m-2"}},
		"hb-1", "hb-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !env.Encrypted {
		t.Fatal("heartbeat payload should be sealed to the maestro")
	}
	payload, err := OpenHeartbeat(env, maestro)
	if err != nil {
		t.Fatal(err)
	}
	if payload.SkillVersion != "skill-2" || len(payload.AckedIDs) != 2 {
		t.Fatalf("heartbeat payload mismatch: %+v", payload)
	}
	if _, err := NewHeartbeatEnvelope(worker, maestro.Public(),
		HeartbeatPayload{AckedIDs: []string{strings.Repeat("x", 200)}},
		"hb-2", "hb-2", time.Now()); err == nil {
		t.Fatal("oversize acked id accepted")
	}
}

func TestHashInviteSecretMatchesStore(t *testing.T) {
	store := NewInviteStore()
	issued, err := store.Issue("worker-a", RoleWorker, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	records := store.Snapshot()
	if len(records) != 1 {
		t.Fatalf("want 1 record, got %d", len(records))
	}
	if !bytes.Equal(records[0].Hash, HashInviteSecret(issued.Secret)) {
		t.Fatal("exported hash does not match the invite store hash")
	}
	if bytes.Contains(records[0].Hash, []byte(issued.Secret)) {
		t.Fatal("hash contains the secret")
	}
}
