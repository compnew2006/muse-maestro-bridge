package maestro

import "muse-maestro-bridge/internal/mailbox"

// The mailbox transport lives in internal/mailbox, shared with the
// member client (Task 4) so both sides speak one relay contract.
// These aliases keep the maestro package's established names.
type (
	MailboxClient  = mailbox.Client
	MailboxMessage = mailbox.Message
)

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
