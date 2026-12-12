package protocol

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// MaxInviteTTL bounds invite lifetime. Invites travel through the
// owner's chat with the client install prompt, so the window between
// pasting and joining is the exposure; short-lived is a requirement,
// not a preference (ADR-0006).
const MaxInviteTTL = 24 * time.Hour

const inviteSecretBytes = 32

// IssuedInvite is returned exactly once, at issue time. Secret is
// join material: hand it to the owner for the install prompt, never
// log it, never store it. The store keeps only its SHA-256 hash.
type IssuedInvite struct {
	Secret    string
	Member    string
	Role      Role
	ExpiresAt time.Time
}

// InviteClaim is what a successful redemption proves: this join is
// for the named member with the named role. The joining member's
// announced identity must match the claim, and sensitive work still
// waits for owner fingerprint confirmation.
type InviteClaim struct {
	Member    string
	Role      Role
	ExpiresAt time.Time
}

// InviteRecord is the persistable, hash-only form of an invite.
// Task 3 stores these; a database leak yields no usable invites.
type InviteRecord struct {
	Hash       []byte     `json:"hash"`
	Member     string     `json:"member"`
	Role       Role       `json:"role"`
	ExpiresAt  time.Time  `json:"expires_at"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
	Revoked    bool       `json:"revoked,omitempty"`
}

func hashInviteSecret(secret string) [32]byte {
	return sha256.Sum256([]byte("muse-maestro-bridge/invite/v1:" + secret))
}

// HashInviteSecret returns the stored hash form of an invite secret.
// The persistent maestro store (Task 3) keeps only this hash; the
// secret itself is shown once at issue and never stored or logged.
func HashInviteSecret(secret string) []byte {
	hash := hashInviteSecret(secret)
	return append([]byte(nil), hash[:]...)
}

// InviteStore issues and redeems one-time invites. Redemption is
// atomic: concurrent attempts with the same secret succeed exactly
// once. Each member has at most one live invite; issuing a new one
// revokes the previous unconsumed invite for that member only.
type InviteStore struct {
	mu      sync.Mutex
	records map[[32]byte]*InviteRecord
}

// NewInviteStore returns an empty InviteStore.
func NewInviteStore() *InviteStore {
	return &InviteStore{records: make(map[[32]byte]*InviteRecord)}
}

// Issue creates an invite for one member and role, expiring after
// ttl. Any previous unconsumed invite for the member is revoked.
func (s *InviteStore) Issue(member string, role Role, ttl time.Duration, now time.Time) (IssuedInvite, error) {
	return s.issueFrom(rand.Reader, member, role, ttl, now)
}

func (s *InviteStore) issueFrom(random io.Reader, member string, role Role, ttl time.Duration, now time.Time) (IssuedInvite, error) {
	if !ValidMemberName(member) {
		return IssuedInvite{}, fmt.Errorf("protocol: invalid member name %q", member)
	}
	if !role.Valid() {
		return IssuedInvite{}, fmt.Errorf("protocol: invalid role %q", role)
	}
	if now.IsZero() {
		return IssuedInvite{}, errors.New("protocol: invite issue time is required")
	}
	if ttl <= 0 || ttl > MaxInviteTTL {
		return IssuedInvite{}, fmt.Errorf("protocol: invite ttl %s outside (0, %s]", ttl, MaxInviteTTL)
	}
	raw := make([]byte, inviteSecretBytes)
	if _, err := io.ReadFull(random, raw); err != nil {
		return IssuedInvite{}, fmt.Errorf("protocol: generate invite secret: %w", err)
	}
	secret := "mbr_invite_" + base64.RawURLEncoding.EncodeToString(raw)
	expiresAt := now.UTC().Add(ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range s.records {
		if record.Member == member && record.ConsumedAt == nil && !record.Revoked {
			record.Revoked = true
		}
	}
	hash := hashInviteSecret(secret)
	s.records[hash] = &InviteRecord{
		Hash:      append([]byte(nil), hash[:]...),
		Member:    member,
		Role:      role,
		ExpiresAt: expiresAt,
	}
	return IssuedInvite{Secret: secret, Member: member, Role: role, ExpiresAt: expiresAt}, nil
}

// Redeem consumes an invite secret atomically. A wrong secret does
// not consume anything. Expiry is exclusive: redeeming at ExpiresAt
// is already too late.
func (s *InviteStore) Redeem(secret string, now time.Time) (InviteClaim, error) {
	if secret == "" || now.IsZero() {
		return InviteClaim{}, ErrInviteInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[hashInviteSecret(secret)]
	if !ok {
		return InviteClaim{}, ErrInviteInvalid
	}
	if record.Revoked {
		return InviteClaim{}, ErrInviteRevoked
	}
	if record.ConsumedAt != nil {
		return InviteClaim{}, ErrInviteUsed
	}
	if !now.UTC().Before(record.ExpiresAt) {
		return InviteClaim{}, ErrInviteExpired
	}
	consumedAt := now.UTC()
	record.ConsumedAt = &consumedAt
	return InviteClaim{Member: record.Member, Role: record.Role, ExpiresAt: record.ExpiresAt}, nil
}

// Revoke revokes the member's live invite, if any, without affecting
// other members. Returns false when there was nothing to revoke.
func (s *InviteStore) Revoke(member string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	revoked := false
	for _, record := range s.records {
		if record.Member == member && record.ConsumedAt == nil && !record.Revoked {
			record.Revoked = true
			revoked = true
		}
	}
	return revoked
}

// Snapshot returns hash-only copies of all invite records, for
// persistence by Task 3. Secrets are unrecoverable from a snapshot.
func (s *InviteStore) Snapshot() []InviteRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := make([]InviteRecord, 0, len(s.records))
	for _, record := range s.records {
		copyRecord := *record
		copyRecord.Hash = append([]byte(nil), record.Hash...)
		if record.ConsumedAt != nil {
			consumedAt := *record.ConsumedAt
			copyRecord.ConsumedAt = &consumedAt
		}
		records = append(records, copyRecord)
	}
	return records
}

// RestoreInviteStore rebuilds a store from a snapshot, preserving
// consumed and revoked state across restarts.
func RestoreInviteStore(records []InviteRecord) (*InviteStore, error) {
	store := NewInviteStore()
	for _, record := range records {
		if len(record.Hash) != sha256.Size {
			return nil, errors.New("protocol: invite record hash has wrong length")
		}
		if !ValidMemberName(record.Member) || !record.Role.Valid() {
			return nil, errors.New("protocol: invite record has invalid member or role")
		}
		var key [32]byte
		copy(key[:], record.Hash)
		if _, exists := store.records[key]; exists {
			return nil, errors.New("protocol: duplicate invite record")
		}
		copyRecord := record
		copyRecord.Hash = append([]byte(nil), record.Hash...)
		store.records[key] = &copyRecord
	}
	return store, nil
}
