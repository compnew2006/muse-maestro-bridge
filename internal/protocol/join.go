package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// JoinPayload is the body of a joining member's first
// member.announce envelope. Unlike a reconnect announce it carries
// the one-time invite secret, so the whole payload is sealed to the
// maestro's encryption key: the mailbox relay sees ciphertext only,
// and the secret never travels or rests in plaintext (ADR-0006).
type JoinPayload struct {
	Identity     PublicIdentity `json:"identity"`
	Fingerprint  string         `json:"fingerprint"`
	SkillVersion string         `json:"skill_version,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
	InviteSecret string         `json:"invite_secret"`
}

const maxCapabilities = 32

func validateCapabilities(capabilities []string) error {
	if len(capabilities) > maxCapabilities {
		return fmt.Errorf("protocol: %d capabilities exceeds %d", len(capabilities), maxCapabilities)
	}
	for _, capability := range capabilities {
		if !validName(capability) || len(capability) > 64 {
			return fmt.Errorf("protocol: invalid capability %q", capability)
		}
	}
	return nil
}

// NewJoinEnvelope builds a member.announce envelope whose payload
// (identity, fingerprint, skill version, capabilities, invite
// secret) is sealed to the maestro and signed by the joining member.
func NewJoinEnvelope(id *Identity, maestro PublicIdentity, inviteSecret, skillVersion string, capabilities []string, envelopeID, idempotencyKey string, sentAt time.Time) (Envelope, error) {
	if id == nil {
		return Envelope{}, errors.New("protocol: nil identity")
	}
	if inviteSecret == "" {
		return Envelope{}, errors.New("protocol: invite secret is required to join")
	}
	if len(skillVersion) > maxNameBytes {
		return Envelope{}, errors.New("protocol: skill version too long")
	}
	if err := validateCapabilities(capabilities); err != nil {
		return Envelope{}, err
	}
	payload, err := json.Marshal(JoinPayload{
		Identity:     id.Public(),
		Fingerprint:  id.Fingerprint(),
		SkillVersion: skillVersion,
		Capabilities: append([]string(nil), capabilities...),
		InviteSecret: inviteSecret,
	})
	if err != nil {
		return Envelope{}, err
	}
	env, err := NewEnvelope(EnvelopeParams{
		ID:             envelopeID,
		IdempotencyKey: idempotencyKey,
		From:           id.Member(),
		To:             maestro.Member,
		Type:           MessageMemberAnnounce,
		Scope:          ScopePrivate,
		Payload:        payload,
		SentAt:         sentAt,
	})
	if err != nil {
		return Envelope{}, err
	}
	if err := env.Seal(id, maestro); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

// OpenJoin decrypts and validates a join envelope at the maestro:
// sealed payload, fingerprint matching the announced keys, sender
// matching the announced member, and the member's self-signature.
// Redeeming the invite and registering the member (pending owner
// fingerprint confirmation) is the maestro store's next step; the
// invite secret in the returned payload must never be logged.
func OpenJoin(env Envelope, maestro *Identity) (JoinPayload, error) {
	if env.Type != MessageMemberAnnounce {
		return JoinPayload{}, fmt.Errorf("protocol: %s is not member.announce", env.Type)
	}
	if !env.Encrypted {
		return JoinPayload{}, errors.New("protocol: join payload must be sealed to the maestro")
	}
	plain, err := env.OpenPayload(maestro)
	if err != nil {
		return JoinPayload{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	var payload JoinPayload
	if err := dec.Decode(&payload); err != nil {
		return JoinPayload{}, fmt.Errorf("protocol: decode join payload: %w", err)
	}
	if err := rejectTrailingData(dec); err != nil {
		return JoinPayload{}, errors.New("protocol: trailing data after join payload")
	}
	fp, err := payload.Identity.Fingerprint()
	if err != nil {
		return JoinPayload{}, err
	}
	if payload.Fingerprint != fp {
		return JoinPayload{}, errors.New("protocol: join fingerprint does not match announced keys")
	}
	if payload.Identity.Member != env.From {
		return JoinPayload{}, errors.New("protocol: join sender does not match announced member")
	}
	if len(payload.SkillVersion) > maxNameBytes {
		return JoinPayload{}, errors.New("protocol: join skill version too long")
	}
	if err := validateCapabilities(payload.Capabilities); err != nil {
		return JoinPayload{}, err
	}
	if payload.InviteSecret == "" {
		return JoinPayload{}, errors.New("protocol: join payload carries no invite secret")
	}
	if err := env.Verify(payload.Identity); err != nil {
		return JoinPayload{}, err
	}
	return payload, nil
}

// HeartbeatPayload is the heartbeat body: the member's skill version
// and the envelope IDs it has durably received, so the maestro can
// stop redelivering them. It is sealed to the maestro; the mailbox
// relay learns neither skill version nor ack state.
type HeartbeatPayload struct {
	SkillVersion string   `json:"skill_version,omitempty"`
	AckedIDs     []string `json:"acked_ids,omitempty"`
}

const maxAckedIDs = 500

func (p HeartbeatPayload) validate() error {
	if len(p.SkillVersion) > maxNameBytes {
		return errors.New("protocol: heartbeat skill version too long")
	}
	if len(p.AckedIDs) > maxAckedIDs {
		return fmt.Errorf("protocol: %d acked ids exceeds %d", len(p.AckedIDs), maxAckedIDs)
	}
	for _, id := range p.AckedIDs {
		if !validName(id) {
			return fmt.Errorf("protocol: invalid acked id %q", id)
		}
	}
	return nil
}

// NewHeartbeatEnvelope builds a heartbeat sealed to the maestro.
func NewHeartbeatEnvelope(id *Identity, maestro PublicIdentity, payload HeartbeatPayload, envelopeID, idempotencyKey string, sentAt time.Time) (Envelope, error) {
	if id == nil {
		return Envelope{}, errors.New("protocol: nil identity")
	}
	if err := payload.validate(); err != nil {
		return Envelope{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, err
	}
	env, err := NewEnvelope(EnvelopeParams{
		ID:             envelopeID,
		IdempotencyKey: idempotencyKey,
		From:           id.Member(),
		To:             maestro.Member,
		Type:           MessageHeartbeat,
		Scope:          ScopePrivate,
		Payload:        body,
		SentAt:         sentAt,
	})
	if err != nil {
		return Envelope{}, err
	}
	if err := env.Seal(id, maestro); err != nil {
		return Envelope{}, err
	}
	return env, nil
}

// OpenHeartbeat decrypts and validates a heartbeat at the maestro.
// Signature and roster checks are the caller's gate (store accept);
// this only proves the payload shape and decryptability.
func OpenHeartbeat(env Envelope, maestro *Identity) (HeartbeatPayload, error) {
	if env.Type != MessageHeartbeat {
		return HeartbeatPayload{}, fmt.Errorf("protocol: %s is not heartbeat", env.Type)
	}
	if !env.Encrypted {
		return HeartbeatPayload{}, errors.New("protocol: heartbeat payload must be sealed to the maestro")
	}
	plain, err := env.OpenPayload(maestro)
	if err != nil {
		return HeartbeatPayload{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(plain))
	dec.DisallowUnknownFields()
	var payload HeartbeatPayload
	if err := dec.Decode(&payload); err != nil {
		return HeartbeatPayload{}, fmt.Errorf("protocol: decode heartbeat payload: %w", err)
	}
	if err := rejectTrailingData(dec); err != nil {
		return HeartbeatPayload{}, errors.New("protocol: trailing data after heartbeat payload")
	}
	if err := payload.validate(); err != nil {
		return HeartbeatPayload{}, err
	}
	return payload, nil
}
