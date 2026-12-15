package protocol

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Role is a member's current function in the team. The owner is not a
// role: the owner is a human outside the bridge (ADR-0006).
type Role string

const (
	RoleMaestro  Role = "maestro"
	RoleWorker   Role = "worker"
	RoleReviewer Role = "reviewer"
)

// Valid reports whether r is a known role.
func (r Role) Valid() bool {
	switch r {
	case RoleMaestro, RoleWorker, RoleReviewer:
		return true
	}
	return false
}

// PublicIdentity is everything other members need to verify and
// encrypt to a member: name, role, Ed25519 signing key, and the
// separate X25519 encryption key (ADR-0006: rotating one must not
// break the other).
type PublicIdentity struct {
	Member              string `json:"member"`
	Role                Role   `json:"role"`
	SigningPublicKey    []byte `json:"signing_public_key"`
	EncryptionPublicKey []byte `json:"encryption_public_key"`
}

// Validate checks the public identity's shape.
func (p PublicIdentity) Validate() error {
	if !ValidMemberName(p.Member) {
		return fmt.Errorf("protocol: invalid member name %q", p.Member)
	}
	if !p.Role.Valid() {
		return fmt.Errorf("protocol: invalid role %q", p.Role)
	}
	if len(p.SigningPublicKey) != ed25519.PublicKeySize {
		return fmt.Errorf("protocol: signing public key is %d bytes, want %d",
			len(p.SigningPublicKey), ed25519.PublicKeySize)
	}
	if len(p.EncryptionPublicKey) != 32 {
		return fmt.Errorf("protocol: encryption public key is %d bytes, want 32",
			len(p.EncryptionPublicKey))
	}
	if _, err := ecdh.X25519().NewPublicKey(p.EncryptionPublicKey); err != nil {
		return fmt.Errorf("protocol: encryption public key: %w", err)
	}
	return nil
}

// Fingerprint is the owner-confirmable identity fingerprint: SHA-256
// over the member name and both public keys (not the role: the
// maestro may reassign a member's current role in the roster without
// invalidating the confirmed identity), grouped for
// reading aloud or comparing in chat. The owner confirms it against a
// value read directly from the member's chat or recorded in advance;
// a maestro confirming it from the join announcement alone proves
// nothing against a stolen invite (ADR-0006).
func (p PublicIdentity) Fingerprint() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte("muse-maestro-bridge/identity-fingerprint/v1\n"))
	for _, field := range [][]byte{
		[]byte(p.Member), p.SigningPublicKey, p.EncryptionPublicKey,
	} {
		fmt.Fprintf(h, "%d:", len(field))
		h.Write(field)
		h.Write([]byte("\n"))
	}
	raw := strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	groups := make([]string, 0, len(raw)/4)
	for i := 0; i < len(raw); i += 4 {
		groups = append(groups, raw[i:i+4])
	}
	return strings.Join(groups, "-"), nil
}

func (p PublicIdentity) clone() PublicIdentity {
	p.SigningPublicKey = append([]byte(nil), p.SigningPublicKey...)
	p.EncryptionPublicKey = append([]byte(nil), p.EncryptionPublicKey...)
	return p
}

func (p PublicIdentity) equal(other PublicIdentity) bool {
	return p.Member == other.Member && p.Role == other.Role &&
		bytes.Equal(p.SigningPublicKey, other.SigningPublicKey) &&
		bytes.Equal(p.EncryptionPublicKey, other.EncryptionPublicKey)
}

// Identity is a member's private identity, generated locally on the
// member's own account. Private keys never travel across the bridge,
// never go to the maestro, and never enter git or logs; ExportPrivate
// exists only so the member client can persist them outside the repo
// with restricted permissions (0600).
type Identity struct {
	member        string
	role          Role
	signingKey    ed25519.PrivateKey
	encryptionKey *ecdh.PrivateKey
}

// GenerateIdentity creates a fresh identity from crypto/rand.
func GenerateIdentity(member string, role Role) (*Identity, error) {
	return GenerateIdentityFrom(rand.Reader, member, role)
}

// GenerateIdentityFrom creates a fresh identity from the given random
// source (tests inject failures here).
func GenerateIdentityFrom(random io.Reader, member string, role Role) (*Identity, error) {
	if !ValidMemberName(member) {
		return nil, fmt.Errorf("protocol: invalid member name %q", member)
	}
	if !role.Valid() {
		return nil, fmt.Errorf("protocol: invalid role %q", role)
	}
	_, signingKey, err := ed25519.GenerateKey(random)
	if err != nil {
		return nil, fmt.Errorf("protocol: generate signing key: %w", err)
	}
	encryptionKey, err := ecdh.X25519().GenerateKey(random)
	if err != nil {
		return nil, fmt.Errorf("protocol: generate encryption key: %w", err)
	}
	return &Identity{
		member:        member,
		role:          role,
		signingKey:    signingKey,
		encryptionKey: encryptionKey,
	}, nil
}

// Renamed returns the same identity — same signing and encryption
// keys, same role — under a new member name (member rename,
// ADR-0011). The fingerprint changes because it covers the name;
// the keys do not, so envelopes sealed to the old name still open
// with the renamed identity re-expressed under the old name, and
// vice versa. Renaming is an owner-approved roster act at the
// maestro; this only re-expresses the local identity.
func (id *Identity) Renamed(member string) (*Identity, error) {
	if id == nil {
		return nil, errors.New("protocol: nil identity")
	}
	if !ValidMemberName(member) {
		return nil, fmt.Errorf("protocol: invalid member name %q", member)
	}
	return &Identity{
		member:        member,
		role:          id.role,
		signingKey:    ed25519.PrivateKey(append([]byte(nil), id.signingKey...)),
		encryptionKey: id.encryptionKey,
	}, nil
}

// Member returns the member name this identity speaks as.
func (id *Identity) Member() string { return id.member }

// Role returns the member's role.
func (id *Identity) Role() Role { return id.role }

// Public returns the shareable public identity.
func (id *Identity) Public() PublicIdentity {
	return PublicIdentity{
		Member:              id.member,
		Role:                id.role,
		SigningPublicKey:    append([]byte(nil), id.signingKey.Public().(ed25519.PublicKey)...),
		EncryptionPublicKey: id.encryptionKey.PublicKey().Bytes(),
	}
}

// IdempotencyEnvelopeID derives the envelope ID for a send that
// carries a caller-chosen idempotency key. Re-sealing the same
// message never reproduces the same wire form (fresh ephemeral key
// and nonce, new sent-at), so wire equality cannot distinguish a
// retry from key reuse with different content. Deriving the ID from
// the key plus every content field makes that distinction exact:
// the same key and content derive the same ID (a duplicate), while
// the same key with any field changed derives a different ID (a
// conflict). The derivation is HMAC keyed by the signing key, so
// the ID that travels to the relay and recipient reveals nothing
// guessable about the sealed payload, unlike a plain content hash.
func (id *Identity) IdempotencyEnvelopeID(to string, typ MessageType, taskID string, scope Scope, idempotencyKey string, payload []byte) string {
	mac := hmac.New(sha256.New, id.signingKey.Seed())
	mac.Write([]byte("muse-maestro-bridge/idempotency-envelope-id/v1\n"))
	for _, field := range [][]byte{
		[]byte(id.member), []byte(to), []byte(typ), []byte(taskID),
		[]byte(scope), []byte(idempotencyKey), payload,
	} {
		fmt.Fprintf(mac, "%d:", len(field))
		mac.Write(field)
		mac.Write([]byte("\n"))
	}
	return "m-" + hex.EncodeToString(mac.Sum(nil)[:16])
}

// Fingerprint returns this identity's owner-confirmable fingerprint.
func (id *Identity) Fingerprint() string {
	fp, err := id.Public().Fingerprint()
	if err != nil {
		// A generated or imported identity is always valid.
		panic(err)
	}
	return fp
}

type privateIdentityWire struct {
	Version       int    `json:"v"`
	Member        string `json:"member"`
	Role          Role   `json:"role"`
	SigningKey    []byte `json:"signing_private_key"`
	EncryptionKey []byte `json:"encryption_private_key"`
	Fingerprint   string `json:"fingerprint"`
	// Signature is the signing key's signature over the version,
	// member, role, fingerprint, and both public keys. The
	// fingerprint deliberately excludes the role (roster
	// reassignment must not invalidate a confirmed identity), so
	// this signature is what covers the role at import time.
	Signature []byte `json:"signature"`
}

// canonical is the signed form of an exported private identity.
// Public keys are passed in because the wire carries private keys;
// both sides derive the public halves from them.
func (w privateIdentityWire) canonical(signingPublicKey, encryptionPublicKey []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("muse-maestro-bridge/private-identity/v1\n")
	for _, field := range [][]byte{
		[]byte(fmt.Sprint(w.Version)), []byte(w.Member), []byte(w.Role),
		[]byte(w.Fingerprint), signingPublicKey, encryptionPublicKey,
	} {
		fmt.Fprintf(&buf, "%d:", len(field))
		buf.Write(field)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// ExportPrivate serializes the private identity for local persistence
// by the member client, signed by the identity's own signing key so
// ImportIdentity can reject tampering with any recorded field,
// including the role. The result is secret material: store it
// outside the repo with 0600 permissions, never log or transmit it.
func (id *Identity) ExportPrivate() ([]byte, error) {
	w := privateIdentityWire{
		Version:       ProtocolVersion,
		Member:        id.member,
		Role:          id.role,
		SigningKey:    append([]byte(nil), id.signingKey...),
		EncryptionKey: id.encryptionKey.Bytes(),
		Fingerprint:   id.Fingerprint(),
	}
	pub := id.Public()
	w.Signature = ed25519.Sign(id.signingKey,
		w.canonical(pub.SigningPublicKey, pub.EncryptionPublicKey))
	return json.Marshal(w)
}

// ImportIdentity restores an identity exported by ExportPrivate,
// rejecting anything whose keys do not match the recorded member,
// role, and fingerprint. The export signature covers the role,
// which the fingerprint deliberately excludes. Note the limit: the
// export contains the private keys, so whoever holds the file can
// re-sign a changed role; the signature catches tampering or
// corruption of the recorded fields, while authority over a
// member's role rests with the invite and the maestro's registry,
// never with this local file.
func ImportIdentity(wire []byte) (*Identity, error) {
	dec := json.NewDecoder(bytes.NewReader(wire))
	dec.DisallowUnknownFields()
	var w privateIdentityWire
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("protocol: decode private identity: %w", err)
	}
	if err := rejectTrailingData(dec); err != nil {
		return nil, errors.New("protocol: trailing data after private identity")
	}
	if w.Version != ProtocolVersion {
		return nil, fmt.Errorf("%w: private identity version %d", ErrUnsupportedVersion, w.Version)
	}
	if !ValidMemberName(w.Member) || !w.Role.Valid() {
		return nil, errors.New("protocol: private identity has invalid member or role")
	}
	if len(w.SigningKey) != ed25519.PrivateKeySize {
		return nil, errors.New("protocol: private identity signing key has wrong length")
	}
	encryptionKey, err := ecdh.X25519().NewPrivateKey(w.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("protocol: private identity encryption key: %w", err)
	}
	id := &Identity{
		member:        w.Member,
		role:          w.Role,
		signingKey:    ed25519.PrivateKey(append([]byte(nil), w.SigningKey...)),
		encryptionKey: encryptionKey,
	}
	if !bytes.Equal(ed25519.NewKeyFromSeed(w.SigningKey[:ed25519.SeedSize]), w.SigningKey) {
		return nil, errors.New("protocol: private identity signing key halves do not match")
	}
	// A changed after signing member or fingerprint no longer matches the keys.
	if id.Fingerprint() != w.Fingerprint {
		return nil, errors.New("protocol: private identity fingerprint does not match its keys")
	}
	// The fingerprint excludes the role by design; the export
	// signature is what binds the recorded role to these keys.
	pub := id.Public()
	if len(w.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(ed25519.PublicKey(pub.SigningPublicKey),
			w.canonical(pub.SigningPublicKey, pub.EncryptionPublicKey), w.Signature) {
		return nil, errors.New("protocol: private identity signature does not verify: member, role, or keys were changed after signing with")
	}
	return id, nil
}

// rejectTrailingData reports an error unless the decoder is at EOF
// (modulo whitespace) after the value already decoded. A second
// Decode is used instead of Decoder.More, which reports false for a
// trailing '}' or ']' and would let that data through.
func rejectTrailingData(dec *json.Decoder) error {
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after JSON value")
	}
	return nil
}

// AnnouncePayload is the member.announce body: the public identity,
// its fingerprint, and the installed skill version. The announcement
// is self-signed (proof the announcer holds the signing key) but is
// not trusted until the invite claim matches and the owner confirms
// the fingerprint (ADR-0006).
type AnnouncePayload struct {
	Identity     PublicIdentity `json:"identity"`
	Fingerprint  string         `json:"fingerprint"`
	SkillVersion string         `json:"skill_version,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
}

// NewAnnounceEnvelope builds and signs a member.announce envelope.
// Public keys are not secret, so the payload travels in plaintext.
func NewAnnounceEnvelope(id *Identity, to, envelopeID, idempotencyKey, skillVersion string, capabilities []string, sentAt time.Time) (Envelope, error) {
	if id == nil {
		return Envelope{}, errors.New("protocol: nil identity")
	}
	if len(skillVersion) > maxNameBytes {
		return Envelope{}, errors.New("protocol: skill version too long")
	}
	if err := validateCapabilities(capabilities); err != nil {
		return Envelope{}, err
	}
	payload, err := json.Marshal(AnnouncePayload{
		Identity:     id.Public(),
		Fingerprint:  id.Fingerprint(),
		SkillVersion: skillVersion,
		Capabilities: append([]string(nil), capabilities...),
	})
	if err != nil {
		return Envelope{}, err
	}
	env, err := NewEnvelope(EnvelopeParams{
		ID:             envelopeID,
		IdempotencyKey: idempotencyKey,
		From:           id.Member(),
		To:             to,
		Type:           MessageMemberAnnounce,
		Scope:          ScopePrivate,
		Payload:        payload,
		SentAt:         sentAt,
	})
	if err != nil {
		return Envelope{}, err
	}
	if err := env.Sign(id); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

// ParseAnnounce validates an announcement envelope: type, plaintext
// payload, fingerprint matching the announced keys, sender matching
// the announced member, and the self-signature. Trust (invite claim,
// owner fingerprint confirmation) is the caller's next step.
func ParseAnnounce(env Envelope) (AnnouncePayload, error) {
	if env.Type != MessageMemberAnnounce {
		return AnnouncePayload{}, fmt.Errorf("protocol: %s is not member.announce", env.Type)
	}
	if env.Encrypted {
		return AnnouncePayload{}, errors.New("protocol: announce payload must be plaintext")
	}
	dec := json.NewDecoder(bytes.NewReader(env.Payload))
	dec.DisallowUnknownFields()
	var payload AnnouncePayload
	if err := dec.Decode(&payload); err != nil {
		return AnnouncePayload{}, fmt.Errorf("protocol: decode announce payload: %w", err)
	}
	if err := rejectTrailingData(dec); err != nil {
		return AnnouncePayload{}, errors.New("protocol: trailing data after announce payload")
	}
	fp, err := payload.Identity.Fingerprint()
	if err != nil {
		return AnnouncePayload{}, err
	}
	if payload.Fingerprint != fp {
		return AnnouncePayload{}, errors.New("protocol: announce fingerprint does not match announced keys")
	}
	if len(payload.SkillVersion) > maxNameBytes {
		return AnnouncePayload{}, errors.New("protocol: announce skill version too long")
	}
	if err := validateCapabilities(payload.Capabilities); err != nil {
		return AnnouncePayload{}, err
	}
	if payload.Identity.Member != env.From {
		return AnnouncePayload{}, errors.New("protocol: announce sender does not match announced member")
	}
	if err := env.Verify(payload.Identity); err != nil {
		return AnnouncePayload{}, err
	}
	return payload, nil
}

// RotationStatement moves a member to fresh keys, signed by the old
// signing key. Rotation without the old key (lost or compromised) is
// not a rotation: it is a new join with a new invite and owner
// fingerprint confirmation (ADR-0006).
type RotationStatement struct {
	Member              string         `json:"member"`
	PreviousFingerprint string         `json:"previous_fingerprint"`
	Identity            PublicIdentity `json:"identity"`
	Fingerprint         string         `json:"fingerprint"`
	IssuedAt            time.Time      `json:"issued_at"`
	Signature           []byte         `json:"signature"`
}

func (s RotationStatement) canonical() []byte {
	var buf bytes.Buffer
	buf.WriteString("muse-maestro-bridge/rotation/v1\n")
	for _, field := range [][]byte{
		[]byte(s.Member), []byte(s.PreviousFingerprint),
		[]byte(s.Identity.Member), []byte(s.Identity.Role),
		s.Identity.SigningPublicKey, s.Identity.EncryptionPublicKey,
		[]byte(s.Fingerprint), []byte(s.IssuedAt.UTC().Format(time.RFC3339Nano)),
	} {
		fmt.Fprintf(&buf, "%d:", len(field))
		buf.Write(field)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

// RotateIdentity generates fresh keys for the same member and role,
// with a statement signed by the old identity.
func RotateIdentity(old *Identity, issuedAt time.Time) (*Identity, RotationStatement, error) {
	if old == nil {
		return nil, RotationStatement{}, errors.New("protocol: nil identity")
	}
	fresh, err := GenerateIdentity(old.member, old.role)
	if err != nil {
		return nil, RotationStatement{}, err
	}
	stmt := RotationStatement{
		Member:              old.member,
		PreviousFingerprint: old.Fingerprint(),
		Identity:            fresh.Public(),
		Fingerprint:         fresh.Fingerprint(),
		IssuedAt:            issuedAt.UTC(),
	}
	stmt.Signature = ed25519.Sign(old.signingKey, stmt.canonical())
	return fresh, stmt, nil
}

// VerifyRotation checks a rotation statement against the member's
// currently trusted public identity. The role must be preserved
// exactly: rotation is self-signed with the old key, so letting it
// change the role would let any worker rotate itself into the
// maestro role and gain owner.override authority. A role change is
// a roster decision by the maestro/owner, never a rotation.
func VerifyRotation(old PublicIdentity, stmt RotationStatement) error {
	if err := old.Validate(); err != nil {
		return err
	}
	if stmt.Member != old.Member || stmt.Identity.Member != old.Member {
		return errors.New("protocol: rotation member does not match trusted identity")
	}
	if stmt.Identity.Role != old.Role {
		return fmt.Errorf("protocol: rotation role %q does not match trusted role %q: role changes are not rotations",
			stmt.Identity.Role, old.Role)
	}
	oldFP, err := old.Fingerprint()
	if err != nil {
		return err
	}
	if stmt.PreviousFingerprint != oldFP {
		return errors.New("protocol: rotation previous fingerprint does not match trusted identity")
	}
	newFP, err := stmt.Identity.Fingerprint()
	if err != nil {
		return err
	}
	if stmt.Fingerprint != newFP {
		return errors.New("protocol: rotation fingerprint does not match new keys")
	}
	if stmt.IssuedAt.IsZero() {
		return errors.New("protocol: rotation issued_at is required")
	}
	if len(stmt.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(ed25519.PublicKey(old.SigningPublicKey), stmt.canonical(), stmt.Signature) {
		return ErrBadSignature
	}
	return nil
}

// Registry is the trusted member set: public identities, whether the
// owner has confirmed each fingerprint, and revocations. A member is
// registered pending confirmation after joining; sensitive work waits
// for confirmation (ADR-0006). Task 3 persists this state.
type Registry struct {
	mu      sync.RWMutex
	members map[string]*registryEntry
}

type registryEntry struct {
	identity  PublicIdentity
	confirmed bool
	revoked   bool
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{members: make(map[string]*registryEntry)}
}

// Register adds a public identity as pending owner confirmation.
// Re-registering the identical identity is idempotent; different keys
// under an existing name are not accepted (that is what rotation and the
// new-join flow are for), as is re-registering a revoked identity.
func (r *Registry) Register(pub PublicIdentity) error {
	if err := pub.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry, ok := r.members[pub.Member]; ok {
		if entry.revoked {
			return fmt.Errorf("%w: %s", ErrRevokedMember, pub.Member)
		}
		if entry.identity.equal(pub) {
			return nil
		}
		return fmt.Errorf("protocol: member %q already registered with different keys", pub.Member)
	}
	r.members[pub.Member] = &registryEntry{identity: pub.clone()}
	return nil
}

// ConfirmFingerprint records the owner's fingerprint confirmation.
// The caller must have obtained the expected fingerprint from the
// owner (read from the member's chat or recorded in advance), never
// from the announcement itself.
func (r *Registry) ConfirmFingerprint(member, fingerprint string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.members[member]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownMember, member)
	}
	if entry.revoked {
		return fmt.Errorf("%w: %s", ErrRevokedMember, member)
	}
	actual, err := entry.identity.Fingerprint()
	if err != nil {
		return err
	}
	normalize := func(fp string) string {
		return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(fp))
	}
	if normalize(fingerprint) != normalize(actual) {
		return errors.New("protocol: fingerprint does not match registered identity")
	}
	entry.confirmed = true
	return nil
}

// IsConfirmed reports whether the owner confirmed the member's
// fingerprint and the identity is not revoked.
func (r *Registry) IsConfirmed(member string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.members[member]
	return ok && entry.confirmed && !entry.revoked
}

// Lookup returns the registered public identity for a member.
func (r *Registry) Lookup(member string) (PublicIdentity, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.members[member]
	if !ok || entry.revoked {
		return PublicIdentity{}, false
	}
	return entry.identity.clone(), true
}

// Revoke revokes a member's identity: later envelopes from it are
// rejected. Other members are unaffected. Returns false if the
// member was unknown or already revoked.
func (r *Registry) Revoke(member string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.members[member]
	if !ok || entry.revoked {
		return false
	}
	entry.revoked = true
	entry.confirmed = false
	return true
}

// IsRevoked reports whether the member's identity is revoked.
func (r *Registry) IsRevoked(member string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, ok := r.members[member]
	return ok && entry.revoked
}

// Members returns the non-revoked public identities, sorted by name.
func (r *Registry) Members() []PublicIdentity {
	r.mu.RLock()
	defer r.mu.RUnlock()
	members := make([]PublicIdentity, 0, len(r.members))
	for _, entry := range r.members {
		if !entry.revoked {
			members = append(members, entry.identity.clone())
		}
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Member < members[j].Member })
	return members
}

// ApplyRotation replaces a member's keys after verifying the
// statement against the currently trusted identity, role included:
// a rotation that changes the role is not accepted (see VerifyRotation).
// Confirmation resets: the owner re-confirms the new fingerprint
// before sensitive work, and the maestro notifies the owner.
func (r *Registry) ApplyRotation(stmt RotationStatement) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.members[stmt.Member]
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownMember, stmt.Member)
	}
	if entry.revoked {
		return fmt.Errorf("%w: %s", ErrRevokedMember, stmt.Member)
	}
	if err := VerifyRotation(entry.identity, stmt); err != nil {
		return err
	}
	entry.identity = stmt.Identity.clone()
	entry.confirmed = false
	return nil
}

// Verify checks an envelope against the registry: the sender must be
// registered, unrevoked, and the signature must verify under the
// registered keys. This is what rejects foreign and unsigned mail.
func (r *Registry) Verify(env Envelope) error {
	if err := env.Validate(); err != nil {
		return err
	}
	r.mu.RLock()
	entry, ok := r.members[env.From]
	var identity PublicIdentity
	revoked := false
	if ok {
		identity = entry.identity.clone()
		revoked = entry.revoked
	}
	r.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %s", ErrUnknownMember, env.From)
	}
	if revoked {
		return fmt.Errorf("%w: %s", ErrRevokedMember, env.From)
	}
	if env.Type == MessageOwnerOverride && identity.Role != RoleMaestro {
		return fmt.Errorf("protocol: owner.override from non-maestro %q refused", env.From)
	}
	return env.Verify(identity)
}

// ValidateJoinClaim checks that an announcement matches the invite
// claim it joined with: same member, same role. The owner still
// confirms the fingerprint before sensitive work.
func ValidateJoinClaim(claim InviteClaim, announce AnnouncePayload) error {
	if announce.Identity.Member != claim.Member {
		return fmt.Errorf("protocol: announced member %q does not match invite for %q",
			announce.Identity.Member, claim.Member)
	}
	if announce.Identity.Role != claim.Role {
		return fmt.Errorf("protocol: announced role %q does not match invite role %q",
			announce.Identity.Role, claim.Role)
	}
	return nil
}
