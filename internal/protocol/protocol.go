// Package protocol is the wire contract between bridge members:
// the signed (and optionally payload-encrypted) envelope, member
// identity (Ed25519 signing + X25519 encryption, ADR-0006), one-time
// join invites, and idempotency-key deduplication.
//
// The package is transport-agnostic and persistence-agnostic: the
// maestro store (Task 3) and member client (Task 4) persist registry,
// invite, and dedup state; this package defines the shapes and the
// verification rules they must enforce. Private keys never leave the
// member's own account; nothing here logs or transmits them.
package protocol

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode"
)

// ProtocolVersion is the only envelope version this build speaks.
// Decode and Validate reject any other version, so a future v2 is an
// explicit upgrade on every member, never a silent reinterpretation.
const ProtocolVersion = 1

const (
	// MaxPayloadBytes bounds one envelope's payload (ciphertext when
	// sealed). Files travel through Task 10's transfer path, not here.
	MaxPayloadBytes = 1 << 20
	// MaxEnvelopeBytes bounds the encoded wire form.
	MaxEnvelopeBytes = 2 << 20
	maxNameBytes     = 128
)

// Sentinel errors. Callers map these to generic external responses
// where distinguishing them would help an outside sender (invites), and log
// the specific cause in the audit log.
var (
	ErrUnsupportedVersion  = errors.New("protocol: unsupported envelope version")
	ErrUnsigned            = errors.New("protocol: envelope is unsigned")
	ErrBadSignature        = errors.New("protocol: envelope signature does not verify")
	ErrUnknownMember       = errors.New("protocol: sender is not a registered member")
	ErrRevokedMember       = errors.New("protocol: sender identity is revoked")
	ErrIdempotencyConflict = errors.New("protocol: idempotency key reused with different content")
	ErrInviteInvalid       = errors.New("protocol: invite is not recognized")
	ErrInviteExpired       = errors.New("protocol: invite has expired")
	ErrInviteUsed          = errors.New("protocol: invite was already redeemed")
	ErrInviteRevoked       = errors.New("protocol: invite was revoked")
)

// MessageType is one of the spec's message kinds. The set is closed:
// an unknown type is rejected, never passed through.
type MessageType string

const (
	MessageTaskAssign     MessageType = "task.assign"
	MessageTaskAccept     MessageType = "task.accept"
	MessageTaskProgress   MessageType = "task.progress"
	MessageTaskResult     MessageType = "task.result"
	MessageReviewRequest  MessageType = "review.request"
	MessageReviewVerdict  MessageType = "review.verdict"
	MessageMemoryAsk      MessageType = "memory.ask"
	MessageMemoryAnswer   MessageType = "memory.answer"
	MessageMemoryRefuse   MessageType = "memory.refuse"
	MessageEscalate       MessageType = "escalate"
	MessageOwnerOverride  MessageType = "owner.override"
	MessageMemberAnnounce MessageType = "member.announce"
	MessageHeartbeat      MessageType = "heartbeat"
	// File transfer (Task 10): a manifest declares an artifact
	// version, chunks carry its bytes sealed to the recipient, and
	// a request asks the maestro for the canonical (or a named)
	// version. Shapes and limits live in internal/files.
	MessageFileManifest MessageType = "file.manifest"
	MessageFileChunk    MessageType = "file.chunk"
	MessageFileRequest  MessageType = "file.request"
	// Side-chat opening (owner addition 2026-12-13): the maestro
	// asks a member to open a new side chat in the member's own
	// account on a named topic; the member answers opened (with
	// the chat title/id when the surface exposes them) or
	// unavailable (with a reason code). Shapes live in
	// internal/chat; direction is enforced at both ends.
	// Effects monitor (ADR-0009 phase 2): a member proposes an
	// effect, the maestro decides deterministically, the member
	// confirms execution with a receipt. Shapes live in
	// internal/task; direction is enforced at both ends.
	MessageEffectPropose   MessageType = "effect.propose"
	MessageEffectDecision  MessageType = "effect.decision"
	MessageEffectConfirm   MessageType = "effect.confirm"
	MessageChatOpen        MessageType = "chat.open"
	MessageChatOpened      MessageType = "chat.opened"
	MessageChatUnavailable MessageType = "chat.unavailable"
	// Evidence deletion (ADR-0013): the maestro's signed order to
	// delete one closed task's local evidence copies, and the
	// member client's signed acknowledgement with deletion counts.
	// Shapes live in internal/evidence; direction is enforced at
	// both ends (delete maestro → member only, deleted member →
	// maestro only). A pre-1.18 client cannot parse these types,
	// so the maestro only sends an order to a member announcing
	// skill >= 1.18.0 and records the rest as blocked, never sent.
	MessageEvidenceDelete  MessageType = "evidence.delete"
	MessageEvidenceDeleted MessageType = "evidence.deleted"
	// Team board (owner order 2026-12-15): a confirmed member asks
	// the maestro who is on the team, and the maestro answers that
	// member only with names, roles, presence, and each member's
	// current task title/state/start. Sensitive tasks appear as a
	// plain sensitive marker with no title or task id, and results
	// and evidence never appear. Shapes live in
	// internal/teamboard; direction is enforced at both ends
	// (request member -> maestro only, board maestro -> member
	// only). A pre-1.22 client cannot parse these types, so the
	// board is only ever an answer to a request from a client that
	// already speaks them; there is no unsolicited board send.
	MessageTeamBoardRequest MessageType = "team.board_request"
	MessageTeamBoard        MessageType = "team.board"
)

var allMessageTypes = []MessageType{
	MessageTaskAssign, MessageTaskAccept, MessageTaskProgress, MessageTaskResult,
	MessageReviewRequest, MessageReviewVerdict, MessageMemoryAsk, MessageMemoryAnswer,
	MessageMemoryRefuse, MessageEscalate, MessageOwnerOverride, MessageMemberAnnounce,
	MessageHeartbeat, MessageFileManifest, MessageFileChunk, MessageFileRequest,
	MessageChatOpen, MessageChatOpened, MessageChatUnavailable,
	MessageEffectPropose, MessageEffectDecision, MessageEffectConfirm,
	MessageEvidenceDelete, MessageEvidenceDeleted,
	MessageTeamBoardRequest, MessageTeamBoard,
}

// AllMessageTypes returns every valid message type.
func AllMessageTypes() []MessageType {
	return append([]MessageType(nil), allMessageTypes...)
}

// Valid reports whether t is a known message type.
func (t MessageType) Valid() bool {
	for _, known := range allMessageTypes {
		if t == known {
			return true
		}
	}
	return false
}

// requiresTask reports whether the type is meaningless without a task.
func (t MessageType) requiresTask() bool {
	switch t {
	case MessageTaskAssign, MessageTaskAccept, MessageTaskProgress, MessageTaskResult,
		MessageReviewRequest, MessageReviewVerdict,
		MessageEffectPropose, MessageEffectDecision, MessageEffectConfirm,
		MessageEvidenceDelete, MessageEvidenceDeleted:
		return true
	}
	return false
}

// Scope bounds how far a scoped insight may spread (RoMem-lite). The
// envelope declares it and the audit log records it; per ADR-0002 the
// bridge cannot technically force the answer text to honour it.
type Scope string

const (
	ScopePrivate  Scope = "private"
	ScopePairwise Scope = "pairwise"
	ScopeSubteam  Scope = "subteam"
)

// Valid reports whether s is a known scope.
func (s Scope) Valid() bool {
	switch s {
	case ScopePrivate, ScopePairwise, ScopeSubteam:
		return true
	}
	return false
}

// Envelope is the one message shape on the bridge. Payload holds the
// application payload bytes (JSON by convention between members), or
// AES-256-GCM ciphertext when Encrypted is set. Signature is the
// sender's Ed25519 signature over every other field, so the mailbox
// relay can neither forge nor alter a message undetected.
type Envelope struct {
	Version        int         `json:"v"`
	ID             string      `json:"id"`
	IdempotencyKey string      `json:"idempotency_key"`
	From           string      `json:"from"`
	To             string      `json:"to"`
	Type           MessageType `json:"type"`
	TaskID         string      `json:"task_id,omitempty"`
	Scope          Scope       `json:"scope"`
	Payload        []byte      `json:"payload,omitempty"`
	SentAt         time.Time   `json:"sent_at"`

	// Encryption fields, set only when Encrypted is true.
	Encrypted          bool   `json:"encrypted,omitempty"`
	EphemeralPublicKey []byte `json:"ephemeral_public_key,omitempty"`
	Nonce              []byte `json:"nonce,omitempty"`

	Signature []byte `json:"signature,omitempty"`
}

// EnvelopeParams carries the caller-chosen envelope fields.
type EnvelopeParams struct {
	ID             string
	IdempotencyKey string
	From           string
	To             string
	Type           MessageType
	TaskID         string
	Scope          Scope
	Payload        []byte
	SentAt         time.Time
}

// NewEnvelope builds a versioned, unsigned envelope. Sign it (or Seal
// it, which also signs) before sending; receivers reject unsigned mail.
func NewEnvelope(p EnvelopeParams) (Envelope, error) {
	env := Envelope{
		Version:        ProtocolVersion,
		ID:             p.ID,
		IdempotencyKey: p.IdempotencyKey,
		From:           p.From,
		To:             p.To,
		Type:           p.Type,
		TaskID:         p.TaskID,
		Scope:          p.Scope,
		Payload:        append([]byte(nil), p.Payload...),
		SentAt:         p.SentAt.UTC(),
	}
	if err := env.Validate(); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

func validName(s string) bool {
	if s == "" || len(s) > maxNameBytes {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// ValidMemberName reports whether name can be a bridge member name.
// Member names double as mailbox member names (ADR-0005), so they
// must fit the mailbox shape: 1..64 bytes of lowercase letters,
// digits, and hyphens, starting with a letter or digit. A name
// outside that shape could register but could never receive relayed
// mail, so identity generation, invites, registration, and envelope
// sender/recipient all enforce it up front. Envelope and task IDs
// keep the wider validName shape (task:1 is a valid ID); only member
// names are constrained.
func ValidMemberName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0:
		default:
			return false
		}
	}
	return true
}

// Validate checks the envelope's shape: version, required fields,
// known type/scope, size bounds, and encryption-field consistency.
// It does not check the signature; use Verify or a Receiver.
func (e Envelope) Validate() error {
	if e.Version != ProtocolVersion {
		return fmt.Errorf("%w: %d", ErrUnsupportedVersion, e.Version)
	}
	for field, value := range map[string]string{
		"id": e.ID, "idempotency_key": e.IdempotencyKey,
	} {
		if !validName(value) {
			return fmt.Errorf("protocol: invalid %s %q", field, value)
		}
	}
	for field, value := range map[string]string{"from": e.From, "to": e.To} {
		if !ValidMemberName(value) {
			return fmt.Errorf("protocol: invalid %s member name %q", field, value)
		}
	}
	if e.TaskID != "" && !validName(e.TaskID) {
		return fmt.Errorf("protocol: invalid task_id %q", e.TaskID)
	}
	if !e.Type.Valid() {
		return fmt.Errorf("protocol: unknown message type %q", e.Type)
	}
	if e.Type.requiresTask() && e.TaskID == "" {
		return fmt.Errorf("protocol: %s requires task_id", e.Type)
	}
	if !e.Scope.Valid() {
		return fmt.Errorf("protocol: unknown scope %q", e.Scope)
	}
	if e.SentAt.IsZero() {
		return errors.New("protocol: sent_at is required")
	}
	if year := e.SentAt.Year(); year < 2000 || year > 2100 {
		return fmt.Errorf("protocol: sent_at year %d out of range", year)
	}
	if len(e.Payload) > MaxPayloadBytes {
		return fmt.Errorf("protocol: payload %d bytes exceeds %d", len(e.Payload), MaxPayloadBytes)
	}
	if e.Encrypted {
		if len(e.EphemeralPublicKey) != 32 {
			return errors.New("protocol: encrypted envelope needs a 32-byte ephemeral public key")
		}
		if len(e.Nonce) != 12 {
			return errors.New("protocol: encrypted envelope needs a 12-byte nonce")
		}
		if len(e.Payload) == 0 {
			return errors.New("protocol: encrypted envelope has empty ciphertext")
		}
	} else if len(e.EphemeralPublicKey) != 0 || len(e.Nonce) != 0 {
		return errors.New("protocol: plaintext envelope carries encryption fields")
	}
	if len(e.Signature) != 0 && len(e.Signature) != ed25519.SignatureSize {
		return fmt.Errorf("protocol: signature is %d bytes, want %d", len(e.Signature), ed25519.SignatureSize)
	}
	return nil
}

// canonical is the deterministic byte form that gets signed: domain
// separator plus length-prefixed fields, so no field-boundary
// ambiguity exists between two different envelopes.
func (e Envelope) canonical() []byte {
	var buf bytes.Buffer
	buf.WriteString("muse-maestro-bridge/envelope/v1\n")
	writeField := func(b []byte) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
		buf.Write(lenBuf[:])
		buf.Write(b)
	}
	writeString := func(s string) { writeField([]byte(s)) }
	var versionBuf [8]byte
	binary.BigEndian.PutUint64(versionBuf[:], uint64(e.Version))
	writeField(versionBuf[:])
	writeString(e.ID)
	writeString(e.IdempotencyKey)
	writeString(e.From)
	writeString(e.To)
	writeString(string(e.Type))
	writeString(e.TaskID)
	writeString(string(e.Scope))
	writeField(e.Payload)
	var sentBuf [8]byte
	binary.BigEndian.PutUint64(sentBuf[:], uint64(e.SentAt.UTC().UnixNano()))
	writeField(sentBuf[:])
	if e.Encrypted {
		writeField([]byte{1})
	} else {
		writeField([]byte{0})
	}
	writeField(e.EphemeralPublicKey)
	writeField(e.Nonce)
	return buf.Bytes()
}

// digest identifies the exact signed content for idempotency conflicts.
func (e Envelope) digest() [32]byte {
	h := sha256.New()
	h.Write(e.canonical())
	h.Write(e.Signature)
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// Sign signs the envelope with the sender's identity. The identity's
// member name must match From: nobody signs as someone else.
func (e *Envelope) Sign(sender *Identity) error {
	if sender == nil {
		return errors.New("protocol: nil sender identity")
	}
	if e.From != sender.Member() {
		return fmt.Errorf("protocol: %q cannot sign for %q", sender.Member(), e.From)
	}
	if err := e.Validate(); err != nil {
		return err
	}
	e.Signature = ed25519.Sign(sender.signingKey, e.canonical())
	return nil
}

// Verify checks shape and the sender's signature against the given
// public identity. It does not check that the sender is registered
// or unrevoked; a Receiver does that against the Registry.
func (e Envelope) Verify(sender PublicIdentity) error {
	if err := e.Validate(); err != nil {
		return err
	}
	if len(e.Signature) == 0 {
		return ErrUnsigned
	}
	if sender.Member != e.From {
		return fmt.Errorf("protocol: identity %q does not match sender %q", sender.Member, e.From)
	}
	if err := sender.Validate(); err != nil {
		return err
	}
	if !ed25519.Verify(ed25519.PublicKey(sender.SigningPublicKey), e.canonical(), e.Signature) {
		return ErrBadSignature
	}
	return nil
}

// associatedData binds ciphertext to the envelope metadata, so a
// relay (or a re-signing sender) cannot move ciphertext between
// envelopes, tasks, or recipients.
func (e Envelope) associatedData() []byte {
	var buf bytes.Buffer
	buf.WriteString("muse-maestro-bridge/payload/v1\n")
	for _, s := range []string{
		e.ID, e.IdempotencyKey, e.From, e.To, string(e.Type), e.TaskID, string(e.Scope),
		e.SentAt.UTC().Format(time.RFC3339Nano),
	} {
		fmt.Fprintf(&buf, "%d:%s\n", len(s), s)
	}
	buf.Write(e.EphemeralPublicKey)
	return buf.Bytes()
}

func payloadKey(shared []byte, e Envelope) ([]byte, error) {
	info := "muse-maestro-bridge/payload-key/v1:" + e.From + "->" + e.To
	return hkdf.Key(sha256.New, shared, e.EphemeralPublicKey, info, 32)
}

// Seal encrypts the payload to the recipient's X25519 key and then
// signs the envelope, so the mailbox relay sees metadata and
// ciphertext only (ADR-0006). This is the normal sending path for
// anything with content; plaintext Sign is for public announcements.
func (e *Envelope) Seal(sender *Identity, recipient PublicIdentity) error {
	return e.sealFrom(rand.Reader, sender, recipient)
}

func (e *Envelope) sealFrom(random io.Reader, sender *Identity, recipient PublicIdentity) error {
	if sender == nil {
		return errors.New("protocol: nil sender identity")
	}
	if e.From != sender.Member() {
		return fmt.Errorf("protocol: %q cannot seal for %q", sender.Member(), e.From)
	}
	if e.To != recipient.Member {
		return fmt.Errorf("protocol: envelope is to %q, recipient identity is %q", e.To, recipient.Member)
	}
	if e.Encrypted {
		return errors.New("protocol: envelope is already encrypted")
	}
	if len(e.Payload) > MaxPayloadBytes-16 {
		return fmt.Errorf("protocol: plaintext payload leaves no room for the %d-byte seal tag", 16)
	}
	if err := recipient.Validate(); err != nil {
		return err
	}
	if err := e.Validate(); err != nil {
		return err
	}
	curve := ecdh.X25519()
	ephemeral, err := curve.GenerateKey(random)
	if err != nil {
		return fmt.Errorf("protocol: generate ephemeral key: %w", err)
	}
	recipientKey, err := curve.NewPublicKey(recipient.EncryptionPublicKey)
	if err != nil {
		return fmt.Errorf("protocol: recipient encryption key: %w", err)
	}
	shared, err := ephemeral.ECDH(recipientKey)
	if err != nil {
		return fmt.Errorf("protocol: key agreement: %w", err)
	}
	e.EphemeralPublicKey = ephemeral.PublicKey().Bytes()
	key, err := payloadKey(shared, *e)
	if err != nil {
		return fmt.Errorf("protocol: derive payload key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return err
	}
	e.Nonce = make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(random, e.Nonce); err != nil {
		return fmt.Errorf("protocol: generate nonce: %w", err)
	}
	e.Payload = gcm.Seal(nil, e.Nonce, e.Payload, e.associatedData())
	e.Encrypted = true
	if len(e.Payload) > MaxPayloadBytes {
		return fmt.Errorf("protocol: sealed payload exceeds %d bytes", MaxPayloadBytes)
	}
	return e.Sign(sender)
}

// OpenPayload decrypts a sealed envelope with the recipient's
// identity. Callers must Verify (or use Receiver.AcceptFor) first:
// decryption alone does not authenticate the sender.
func (e Envelope) OpenPayload(recipient *Identity) ([]byte, error) {
	if recipient == nil {
		return nil, errors.New("protocol: nil recipient identity")
	}
	if e.To != recipient.Member() {
		return nil, fmt.Errorf("protocol: envelope is to %q, not %q", e.To, recipient.Member())
	}
	if !e.Encrypted {
		return nil, errors.New("protocol: envelope payload is not encrypted")
	}
	if err := e.Validate(); err != nil {
		return nil, err
	}
	curve := ecdh.X25519()
	ephemeral, err := curve.NewPublicKey(e.EphemeralPublicKey)
	if err != nil {
		return nil, fmt.Errorf("protocol: ephemeral public key: %w", err)
	}
	shared, err := recipient.encryptionKey.ECDH(ephemeral)
	if err != nil {
		return nil, fmt.Errorf("protocol: key agreement: %w", err)
	}
	key, err := payloadKey(shared, e)
	if err != nil {
		return nil, fmt.Errorf("protocol: derive payload key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, e.Nonce, e.Payload, e.associatedData())
	if err != nil {
		return nil, errors.New("protocol: payload decryption failed")
	}
	return plain, nil
}

// Encode renders the envelope as strict JSON wire bytes.
func Encode(e Envelope) ([]byte, error) {
	if err := e.Validate(); err != nil {
		return nil, err
	}
	wire, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(wire) > MaxEnvelopeBytes {
		return nil, fmt.Errorf("protocol: encoded envelope exceeds %d bytes", MaxEnvelopeBytes)
	}
	return wire, nil
}

// Decode parses wire bytes strictly: unknown fields, trailing data,
// oversize input, and unsupported versions are all rejected. The
// signature is not checked here; use Verify or a Receiver.
func Decode(wire []byte) (Envelope, error) {
	if len(wire) > MaxEnvelopeBytes {
		return Envelope{}, fmt.Errorf("protocol: encoded envelope exceeds %d bytes", MaxEnvelopeBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(wire))
	dec.DisallowUnknownFields()
	var env Envelope
	if err := dec.Decode(&env); err != nil {
		return Envelope{}, fmt.Errorf("protocol: decode envelope: %w", err)
	}
	if err := rejectTrailingData(dec); err != nil {
		return Envelope{}, errors.New("protocol: trailing data after envelope")
	}
	env.SentAt = env.SentAt.UTC()
	if err := env.Validate(); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

// Deduper records accepted (sender, idempotency key) pairs. The same
// key with identical content is a duplicate delivery; the same key
// with different content is a conflict and must surface, never
// silently replace the first message. Task 3 persists this state;
// the in-memory form is the reference semantics.
type Deduper struct {
	mu   sync.Mutex
	seen map[string][32]byte
}

// NewDeduper returns an empty Deduper.
func NewDeduper() *Deduper {
	return &Deduper{seen: make(map[string][32]byte)}
}

// CheckAndRecord atomically reports whether env is a duplicate of an
// already-recorded envelope, recording it if not.
func (d *Deduper) CheckAndRecord(env Envelope) (duplicate bool, err error) {
	key := env.From + "\x00" + env.IdempotencyKey
	digest := env.digest()
	d.mu.Lock()
	defer d.mu.Unlock()
	if previous, ok := d.seen[key]; ok {
		if previous == digest {
			return true, nil
		}
		return false, ErrIdempotencyConflict
	}
	d.seen[key] = digest
	return false, nil
}

// Receiver is the inbound gate: registry membership, revocation, and
// signature are checked before an envelope's idempotency key is
// recorded, so rejected mail never burns a key and foreign mail is
// not accepted before it can wake anyone (Task 4 builds on this).
type Receiver struct {
	registry *Registry
	deduper  *Deduper
}

// NewReceiver returns a Receiver trusting the given registry.
func NewReceiver(registry *Registry) *Receiver {
	return &Receiver{registry: registry, deduper: NewDeduper()}
}

// Accept verifies env and records its idempotency key, reporting
// duplicate deliveries. When duplicate is true the caller must not
// execute the message again. It does not decrypt; routing parties (the
// maestro) accept envelopes addressed to other members this way.
func (r *Receiver) Accept(env Envelope) (duplicate bool, err error) {
	if err := r.registry.Verify(env); err != nil {
		return false, err
	}
	return r.deduper.CheckAndRecord(env)
}

// AcceptFor is Accept for the addressed member (duplicate likewise
// means: do not execute again): it also decrypts a
// sealed payload (or returns the plaintext payload) and only records
// the idempotency key after decryption succeeds, so a validly signed
// but undecryptable copy cannot block the genuine delivery.
func (r *Receiver) AcceptFor(env Envelope, recipient *Identity) (payload []byte, duplicate bool, err error) {
	if recipient == nil {
		return nil, false, errors.New("protocol: nil recipient identity")
	}
	if env.To != recipient.Member() {
		return nil, false, fmt.Errorf("protocol: envelope is to %q, not %q", env.To, recipient.Member())
	}
	if err := r.registry.Verify(env); err != nil {
		return nil, false, err
	}
	if env.Encrypted {
		payload, err = env.OpenPayload(recipient)
		if err != nil {
			return nil, false, err
		}
	} else {
		payload = append([]byte(nil), env.Payload...)
	}
	duplicate, err = r.deduper.CheckAndRecord(env)
	if err != nil {
		return nil, false, err
	}
	return payload, duplicate, nil
}
