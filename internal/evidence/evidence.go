// Package evidence is the payload contract for signed local
// evidence deletion (ADR-0013): the maestro orders a member to
// delete one closed task's local evidence copies
// (evidence.delete, maestro → member only) and the member client
// acknowledges with what it actually deleted (evidence.deleted,
// member → maestro only).
//
// The acknowledgement proves only what the client store held:
// inbound payloads, outbound wire copies, and downloaded artifact
// files/records the client assembled. It cannot prove anything
// about copies outside the client (the agent's memory or chat,
// files the agent copied elsewhere, backups, screenshots) —
// those stay a skill obligation, stated as such in ADR-0013 and
// the skill, never presented as a technical guarantee.
package evidence

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"wakilmesh/internal/protocol"
)

// ErrInvalidPayload marks a deletion payload that fails its
// strict shape or travels in a direction the contract forbids.
var ErrInvalidPayload = errors.New("evidence: invalid payload")

const (
	maxTaskIDBytes   = 128
	maxEnvelopeBytes = 128
	maxReasonBytes   = 512
	maxDetailBytes   = 512
	// MaxDeletedCount bounds one acknowledgement count. A client
	// queue is hard-capped far below this; a larger claim is a
	// malformed or forged ack, not a big deletion.
	MaxDeletedCount = 100000
)

// Delete reasons (closed set): why the maestro ordered deletion.
const (
	ReasonRetentionExpired = "retention_expired"
	ReasonOwnerPurge       = "owner_purge"
)

// Delete is an evidence.delete payload (maestro → member). The
// envelope task_id carries the same task; both must agree.
type Delete struct {
	TaskID   string    `json:"task_id"`
	Reason   string    `json:"reason"`
	ClosedAt time.Time `json:"closed_at"`
	// PurgeDigest is the aggregate SHA-256 the maestro recorded
	// for the envelopes it deleted, so the order is bound to one
	// recorded purge, not a free-floating instruction.
	PurgeDigest string `json:"purge_digest"`
}

// Deleted is an evidence.deleted payload (member → maestro): the
// signed acknowledgement. Counts are what the client actually
// removed from its own store in this order's execution; a repeat
// order after a lost ack truthfully reports zeros.
type Deleted struct {
	TaskID                 string    `json:"task_id"`
	OrderEnvelopeID        string    `json:"order_envelope_id"`
	Scope                  string    `json:"scope"` // always ScopeClientStore
	InboundDeleted         int       `json:"inbound_deleted"`
	OutboundDeleted        int       `json:"outbound_deleted"`
	ArtifactFilesDeleted   int       `json:"artifact_files_deleted"`
	ArtifactRecordsDeleted int       `json:"artifact_records_deleted"`
	CompletedAt            time.Time `json:"completed_at"`
	Detail                 string    `json:"detail,omitempty"`
}

// ScopeClientStore is the only acknowledgement scope: the member
// client's own durable store and assembled artifact files.
const ScopeClientStore = "client_store"

func validID(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func decodeStrict(payload []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing data", ErrInvalidPayload)
	}
	return nil
}

// ParseDelete parses and validates an evidence.delete payload.
func ParseDelete(payload []byte) (Delete, error) {
	var d Delete
	if err := decodeStrict(payload, &d); err != nil {
		return Delete{}, err
	}
	if !validID(d.TaskID, maxTaskIDBytes) {
		return Delete{}, fmt.Errorf("%w: task_id shape", ErrInvalidPayload)
	}
	if d.Reason != ReasonRetentionExpired && d.Reason != ReasonOwnerPurge {
		return Delete{}, fmt.Errorf("%w: reason %q", ErrInvalidPayload, d.Reason)
	}
	if d.ClosedAt.IsZero() {
		return Delete{}, fmt.Errorf("%w: closed_at is required", ErrInvalidPayload)
	}
	if len(d.PurgeDigest) != 64 || strings.Trim(d.PurgeDigest, "0123456789abcdef") != "" {
		return Delete{}, fmt.Errorf("%w: purge_digest must be a sha256 hex digest", ErrInvalidPayload)
	}
	return d, nil
}

// ParseDeleted parses and validates an evidence.deleted payload.
func ParseDeleted(payload []byte) (Deleted, error) {
	var d Deleted
	if err := decodeStrict(payload, &d); err != nil {
		return Deleted{}, err
	}
	if !validID(d.TaskID, maxTaskIDBytes) || !validID(d.OrderEnvelopeID, maxEnvelopeBytes) {
		return Deleted{}, fmt.Errorf("%w: task_id/order_envelope_id shape", ErrInvalidPayload)
	}
	if d.Scope != ScopeClientStore {
		return Deleted{}, fmt.Errorf("%w: scope %q, want %q", ErrInvalidPayload, d.Scope, ScopeClientStore)
	}
	for name, n := range map[string]int{
		"inbound_deleted":          d.InboundDeleted,
		"outbound_deleted":         d.OutboundDeleted,
		"artifact_files_deleted":   d.ArtifactFilesDeleted,
		"artifact_records_deleted": d.ArtifactRecordsDeleted,
	} {
		if n < 0 || n > MaxDeletedCount {
			return Deleted{}, fmt.Errorf("%w: %s=%d out of bounds", ErrInvalidPayload, name, n)
		}
	}
	if d.CompletedAt.IsZero() {
		return Deleted{}, fmt.Errorf("%w: completed_at is required", ErrInvalidPayload)
	}
	if len(d.Detail) > maxDetailBytes {
		return Deleted{}, fmt.Errorf("%w: detail too long", ErrInvalidPayload)
	}
	return d, nil
}

// MarshalDelete validates and encodes a deletion order.
func MarshalDelete(d Delete) ([]byte, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	if _, err := ParseDelete(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// MarshalDeleted validates and encodes a deletion acknowledgement.
func MarshalDeleted(d Deleted) ([]byte, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	if _, err := ParseDeleted(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// ValidatePayload checks the payload shape for the two evidence
// types and ignores every other type, mirroring the other payload
// packages so send/receive paths can call it unconditionally.
func ValidatePayload(typ protocol.MessageType, payload []byte) error {
	switch typ {
	case protocol.MessageEvidenceDelete:
		_, err := ParseDelete(payload)
		return err
	case protocol.MessageEvidenceDeleted:
		_, err := ParseDeleted(payload)
		return err
	}
	return nil
}

// TaskIDOf returns the task a deletion payload is bound to, or ""
// when the type/payload does not carry one.
func TaskIDOf(typ protocol.MessageType, payload []byte) string {
	switch typ {
	case protocol.MessageEvidenceDelete:
		if d, err := ParseDelete(payload); err == nil {
			return d.TaskID
		}
	case protocol.MessageEvidenceDeleted:
		if d, err := ParseDeleted(payload); err == nil {
			return d.TaskID
		}
	}
	return ""
}

// IsEvidenceType reports whether typ is a deletion order/ack.
func IsEvidenceType(typ protocol.MessageType) bool {
	return typ == protocol.MessageEvidenceDelete || typ == protocol.MessageEvidenceDeleted
}
