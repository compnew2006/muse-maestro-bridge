package protocol

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

var testTime = time.Date(2026, 12, 12, 23, 39, 0, 0, time.UTC)

func mustIdentity(t *testing.T, member string, role Role) *Identity {
	t.Helper()
	id, err := GenerateIdentity(member, role)
	if err != nil {
		t.Fatalf("GenerateIdentity(%q): %v", member, err)
	}
	return id
}

func mustEnvelope(t *testing.T, from, to string, typ MessageType, payload string) Envelope {
	t.Helper()
	env, err := NewEnvelope(EnvelopeParams{
		ID:             "env-" + from + "-" + to + "-" + string(typ),
		IdempotencyKey: "idem-" + from + "-" + to + "-" + string(typ),
		From:           from,
		To:             to,
		Type:           typ,
		TaskID:         "task-1",
		Scope:          ScopePairwise,
		Payload:        []byte(payload),
		SentAt:         testTime,
	})
	if err != nil {
		t.Fatalf("NewEnvelope: %v", err)
	}
	return env
}

func TestEnvelopeRoundTripVersionAndSignature(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	env := mustEnvelope(t, "alice", "maestro", MessageTaskResult, `{"ok":true}`)
	if env.Version != ProtocolVersion || ProtocolVersion != 1 {
		t.Fatalf("version = %d, ProtocolVersion = %d, want 1", env.Version, ProtocolVersion)
	}
	if err := env.Sign(alice); err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := env.Verify(alice.Public()); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	wire, err := Encode(env)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := Decode(wire)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.ID != env.ID || got.IdempotencyKey != env.IdempotencyKey || got.From != env.From ||
		got.To != env.To || got.Type != env.Type || got.TaskID != env.TaskID || got.Scope != env.Scope ||
		!bytes.Equal(got.Payload, env.Payload) || !got.SentAt.Equal(env.SentAt) ||
		!bytes.Equal(got.Signature, env.Signature) || got.Version != env.Version {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, env)
	}
	if err := got.Verify(alice.Public()); err != nil {
		t.Fatalf("Verify decoded: %v", err)
	}
}

func TestAllSpecMessageTypesAreValid(t *testing.T) {
	want := []MessageType{
		MessageTaskAssign, MessageTaskAccept, MessageTaskProgress, MessageTaskResult,
		MessageReviewRequest, MessageReviewVerdict, MessageMemoryAsk, MessageMemoryAnswer,
		MessageMemoryRefuse, MessageEscalate, MessageOwnerOverride, MessageMemberAnnounce,
		MessageHeartbeat, MessageFileManifest, MessageFileChunk, MessageFileRequest,
		MessageChatOpen, MessageChatOpened, MessageChatUnavailable,
		MessageEffectPropose, MessageEffectDecision, MessageEffectConfirm,
		MessageEvidenceDelete, MessageEvidenceDeleted,
		MessageTeamBoardRequest, MessageTeamBoard,
	}
	if len(AllMessageTypes()) != len(want) {
		t.Fatalf("AllMessageTypes len = %d, want %d", len(AllMessageTypes()), len(want))
	}
	for _, typ := range want {
		if !typ.Valid() {
			t.Errorf("%q should be valid", typ)
		}
	}
	if MessageType("task.unknown").Valid() {
		t.Error("unknown type reported valid")
	}
}

func TestEnvelopeValidationRejectsBadShapes(t *testing.T) {
	base := EnvelopeParams{
		ID: "env-1", IdempotencyKey: "idem-1", From: "alice", To: "maestro",
		Type: MessageHeartbeat, Scope: ScopePrivate, Payload: []byte(`{}`), SentAt: testTime,
	}
	cases := map[string]func(*EnvelopeParams){
		"missing id":             func(p *EnvelopeParams) { p.ID = "" },
		"missing idempotency":    func(p *EnvelopeParams) { p.IdempotencyKey = "" },
		"missing from":           func(p *EnvelopeParams) { p.From = "" },
		"missing to":             func(p *EnvelopeParams) { p.To = "" },
		"unknown type":           func(p *EnvelopeParams) { p.Type = "nope" },
		"unknown scope":          func(p *EnvelopeParams) { p.Scope = "everyone" },
		"zero sent-at":           func(p *EnvelopeParams) { p.SentAt = time.Time{} },
		"task type without task": func(p *EnvelopeParams) { p.Type = MessageTaskAssign },
		"review without task":    func(p *EnvelopeParams) { p.Type = MessageReviewVerdict },
		"oversize payload":       func(p *EnvelopeParams) { p.Payload = make([]byte, MaxPayloadBytes+1) },
		"control in id":          func(p *EnvelopeParams) { p.ID = "env\n1" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := base
			mutate(&p)
			if _, err := NewEnvelope(p); err == nil {
				t.Fatal("NewEnvelope succeeded, want error")
			}
		})
	}
}

func TestDecodeRejectsUnsupportedVersionUnknownAndTrailing(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	env := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	if err := env.Sign(alice); err != nil {
		t.Fatal(err)
	}
	wire, err := Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	badVersion := bytes.Replace(wire, []byte(`"v":1`), []byte(`"v":2`), 1)
	if _, err := Decode(badVersion); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("bad version err = %v, want ErrUnsupportedVersion", err)
	}
	unknown := bytes.Replace(wire, []byte(`"v":1`), []byte(`"v":1,"surprise":true`), 1)
	if _, err := Decode(unknown); err == nil {
		t.Fatal("unknown field accepted")
	}
	if _, err := Decode(append(wire, []byte(` {}`)...)); err == nil {
		t.Fatal("trailing JSON accepted")
	}
	// Decoder.More reports false for a trailing '}' or ']'; strict
	// decoding must still reject them (PR #6 re-review).
	for _, trailing := range []string{`}`, `]`, ` garbage`} {
		if _, err := Decode(append(append([]byte(nil), wire...), trailing...)); err == nil {
			t.Fatalf("trailing data %q accepted", trailing)
		}
	}
	if _, err := Decode(make([]byte, MaxEnvelopeBytes+1)); err == nil {
		t.Fatal("oversize wire accepted")
	}
}

func TestUnsignedTamperedForeignAndRevokedRejected(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	mallory := mustIdentity(t, "mallory", RoleWorker)
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	recv := NewReceiver(reg)

	unsigned := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	if _, err := recv.Accept(unsigned); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("unsigned err = %v, want ErrUnsigned", err)
	}

	signed := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	signed.ID, signed.IdempotencyKey = "env-signed", "idem-signed"
	if err := signed.Sign(alice); err != nil {
		t.Fatal(err)
	}
	tampered := signed
	tampered.Payload = []byte(`{"evil":true}`)
	if _, err := recv.Accept(tampered); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered err = %v, want ErrBadSignature", err)
	}
	// A rejected envelope must not burn its idempotency key.
	if dup, err := recv.Accept(signed); err != nil || dup {
		t.Fatalf("Accept(signed) = dup %v err %v, want first accept", dup, err)
	}

	foreign := mustEnvelope(t, "mallory", "maestro", MessageHeartbeat, `{}`)
	if err := foreign.Sign(mallory); err != nil {
		t.Fatal(err)
	}
	if _, err := recv.Accept(foreign); !errors.Is(err, ErrUnknownMember) {
		t.Fatalf("foreign err = %v, want ErrUnknownMember", err)
	}

	second := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	second.ID, second.IdempotencyKey = "env-2", "idem-2"
	if err := second.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if !reg.Revoke("alice") {
		t.Fatal("Revoke(alice) = false")
	}
	if _, err := recv.Accept(second); !errors.Is(err, ErrRevokedMember) {
		t.Fatalf("revoked err = %v, want ErrRevokedMember", err)
	}
}

func TestSealedEnvelopeEncryptsPayloadToRecipient(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	maestro := mustIdentity(t, "maestro", RoleMaestro)
	other := mustIdentity(t, "other", RoleReviewer)
	secret := `{"answer":"scoped insight, not for the mailbox"}`
	env := mustEnvelope(t, "alice", "maestro", MessageMemoryAnswer, secret)
	if err := env.Seal(alice, maestro.Public()); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !env.Encrypted || len(env.EphemeralPublicKey) != 32 || len(env.Nonce) == 0 {
		t.Fatalf("sealed envelope missing encryption fields: %+v", env)
	}
	if bytes.Contains(env.Payload, []byte("scoped insight")) {
		t.Fatal("ciphertext contains plaintext")
	}
	wire, err := Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("scoped insight")) {
		t.Fatal("wire contains plaintext")
	}
	decoded, err := Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	if err := decoded.Verify(alice.Public()); err != nil {
		t.Fatalf("Verify sealed: %v", err)
	}
	plain, err := decoded.OpenPayload(maestro)
	if err != nil {
		t.Fatalf("OpenPayload: %v", err)
	}
	if string(plain) != secret {
		t.Fatalf("plaintext = %s, want %s", plain, secret)
	}
	if _, err := decoded.OpenPayload(other); err == nil {
		t.Fatal("wrong recipient opened payload")
	}
	tampered := decoded
	tampered.Payload = append([]byte(nil), decoded.Payload...)
	tampered.Payload[0] ^= 0xff
	if _, err := tampered.OpenPayload(maestro); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
	if err := tampered.Verify(alice.Public()); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered verify err = %v, want ErrBadSignature", err)
	}
	// Metadata is authenticated as AEAD associated data too: even a
	// re-signed envelope with swapped task id must not decrypt.
	resigned := decoded
	resigned.TaskID = "task-2"
	if err := resigned.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if _, err := resigned.OpenPayload(maestro); err == nil {
		t.Fatal("metadata-swapped ciphertext opened")
	}
}

func TestSealRejectsMismatchedParties(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	bob := mustIdentity(t, "bob", RoleWorker)
	env := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	if err := env.Seal(bob, bob.Public()); err == nil {
		t.Fatal("Seal with wrong sender succeeded")
	}
	if err := env.Seal(alice, bob.Public()); err == nil {
		t.Fatal("Seal to wrong recipient succeeded")
	}
}

func TestIdempotencyDuplicateConflictAndPerSenderKeys(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	bob := mustIdentity(t, "bob", RoleWorker)
	reg := NewRegistry()
	for _, id := range []*Identity{alice, bob} {
		if err := reg.Register(id.Public()); err != nil {
			t.Fatal(err)
		}
	}
	recv := NewReceiver(reg)

	env := mustEnvelope(t, "alice", "maestro", MessageTaskResult, `{"n":1}`)
	if err := env.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if dup, err := recv.Accept(env); err != nil || dup {
		t.Fatalf("first Accept = %v, %v", dup, err)
	}
	if dup, err := recv.Accept(env); err != nil || !dup {
		t.Fatalf("second Accept = %v, %v, want duplicate", dup, err)
	}

	conflict := mustEnvelope(t, "alice", "maestro", MessageTaskResult, `{"n":2}`)
	conflict.ID = "env-different"
	conflict.IdempotencyKey = env.IdempotencyKey
	if err := conflict.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if _, err := recv.Accept(conflict); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("conflict err = %v, want ErrIdempotencyConflict", err)
	}

	// The same key from a different sender is a different message.
	bobs := mustEnvelope(t, "bob", "maestro", MessageTaskResult, `{"n":1}`)
	bobs.IdempotencyKey = env.IdempotencyKey
	if err := bobs.Sign(bob); err != nil {
		t.Fatal(err)
	}
	if dup, err := recv.Accept(bobs); err != nil || dup {
		t.Fatalf("bob Accept = %v, %v", dup, err)
	}
}

func TestAcceptForDecryptsAndDoesNotBurnKeyOnFailure(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	maestro := mustIdentity(t, "maestro", RoleMaestro)
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	recv := NewReceiver(reg)

	env := mustEnvelope(t, "alice", "maestro", MessageMemoryAnswer, `{"a":1}`)
	if err := env.Seal(alice, maestro.Public()); err != nil {
		t.Fatal(err)
	}
	// Validly signed but undecryptable copy first.
	broken := env
	broken.Payload = append([]byte(nil), env.Payload...)
	broken.Payload[0] ^= 0xff
	if err := broken.Sign(alice); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recv.AcceptFor(broken, maestro); err == nil {
		t.Fatal("AcceptFor(broken) succeeded")
	}
	plain, dup, err := recv.AcceptFor(env, maestro)
	if err != nil || dup || string(plain) != `{"a":1}` {
		t.Fatalf("AcceptFor = %q dup %v err %v", plain, dup, err)
	}
	plain, dup, err = recv.AcceptFor(env, maestro)
	if err != nil || !dup || string(plain) != `{"a":1}` {
		t.Fatalf("AcceptFor duplicate = %q dup %v err %v", plain, dup, err)
	}
	if _, _, err := recv.AcceptFor(env, alice); err == nil {
		t.Fatal("AcceptFor wrong recipient succeeded")
	}
}

func TestConcurrentDuplicateAcceptExactlyOnce(t *testing.T) {
	alice := mustIdentity(t, "alice", RoleWorker)
	reg := NewRegistry()
	if err := reg.Register(alice.Public()); err != nil {
		t.Fatal(err)
	}
	recv := NewReceiver(reg)
	env := mustEnvelope(t, "alice", "maestro", MessageHeartbeat, `{}`)
	if err := env.Sign(alice); err != nil {
		t.Fatal(err)
	}
	const n = 16
	var wg sync.WaitGroup
	results := make(chan bool, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dup, err := recv.Accept(env)
			if err != nil {
				t.Errorf("Accept: %v", err)
				return
			}
			results <- dup
		}()
	}
	wg.Wait()
	close(results)
	firsts := 0
	for dup := range results {
		if !dup {
			firsts++
		}
	}
	if firsts != 1 {
		t.Fatalf("first accepts = %d, want exactly 1", firsts)
	}
	if strings.Contains(env.ID, " ") {
		t.Fatal("unreachable")
	}
}
