package maestro

import "wakilmesh/internal/mailbox"

// The mailbox transport lives in internal/mailbox, shared with the
// member client (Task 4) so both sides speak one relay contract.
// These aliases keep the maestro package's established names.
type (
	MailboxClient  = mailbox.Client
	MailboxMessage = mailbox.Message
	PushEvent      = mailbox.PushEvent
)

// PushFallbackInterval is the rare safety-poll cadence while relay
// push is connected (ADR-0014).
const PushFallbackInterval = mailbox.PushFallbackInterval

var (
	ErrMailboxAuth         = mailbox.ErrAuth
	ErrMailboxConflict     = mailbox.ErrConflict
	ErrMailboxTooLarge     = mailbox.ErrTooLarge
	ErrMailboxInvalidShape = mailbox.ErrInvalidShape
)

// MaxMailboxBody mirrors the Worker relay's body cap.
const MaxMailboxBody = mailbox.MaxBody

// JoinMailbox redeems a one-time mailbox invite for a member token.
var JoinMailbox = mailbox.Join
