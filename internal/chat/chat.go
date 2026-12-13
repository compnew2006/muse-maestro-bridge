// Package chat is the side-chat payload contract (owner addition
// 2026-12-13): chat.open asks a member to open a new side chat in
// the member's own account on a named topic, and the member answers
// chat.opened (chat title/id when the surface exposes them) or
// chat.unavailable (a reason code, never silence).
//
// The bridge cannot open a chat inside another account; it can only
// ask, record the answer, and surface unavailability so the owner
// can open the chat. Whether a woken member agent can create a side
// chat depends on the tools its own account exposes in that turn —
// the team skill carries the instruction and the honest fallback
// (work in the current wake turn, ask the owner to open the chat).
//
// Payloads travel sealed, so structure is validated at the two ends
// that can read them, exactly like the task lifecycle shapes.
// Direction is part of the contract: chat.open flows maestro →
// member only, the replies member → maestro only; both services
// refuse the reverse directions visibly.
package chat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"muse-maestro-bridge/internal/protocol"
)

// ErrInvalidPayload marks a chat payload that fails its strict
// shape or travels in a direction the contract does not allow.
var ErrInvalidPayload = errors.New("chat: invalid payload")

// Payload size caps: a topic is a chat title, a purpose is a short
// brief, a detail is one honest sentence or two. Anything larger
// belongs in a task brief or a file.
const (
	MaxTopicBytes     = 200
	MaxPurposeBytes   = 2000
	MaxChatTitleBytes = 200
	MaxChatIDBytes    = 128
	MaxDetailBytes    = 1000
	MaxTaskIDBytes    = 128
)

// Open is a chat.open payload (maestro → member): open a new side
// chat titled Topic, for Purpose, optionally bound to a task. When
// TaskID is set the envelope carries the same task_id.
type Open struct {
	Topic   string `json:"topic"`
	Purpose string `json:"purpose"`
	TaskID  string `json:"task_id,omitempty"`
}

// Opened is a chat.opened payload (member → maestro): the side chat
// exists. ChatTitle/ChatID are reported when the member's surface
// exposes them; a bare topic echo is still a valid report.
type Opened struct {
	Topic     string `json:"topic"`
	ChatTitle string `json:"chat_title,omitempty"`
	ChatID    string `json:"chat_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
}

// ReasonCode is why a member could not open the side chat. The set
// is closed so the maestro/owner can act on it without parsing free
// text; Detail carries the human sentence.
type ReasonCode string

const (
	// ReasonNoSideChatTool: the member's account/turn exposes no
	// side-chat creation tool (the common wake-turn case).
	ReasonNoSideChatTool ReasonCode = "no_side_chat_tool"
	// ReasonOwnerMustOpen: only the owner can open this chat
	// (permissions, surface, or account policy).
	ReasonOwnerMustOpen ReasonCode = "owner_must_open"
	// ReasonOther: anything else; Detail must say what.
	ReasonOther ReasonCode = "other"
)

// Valid reports whether r is a known reason code.
func (r ReasonCode) Valid() bool {
	switch r {
	case ReasonNoSideChatTool, ReasonOwnerMustOpen, ReasonOther:
		return true
	}
	return false
}

// Unavailable is a chat.unavailable payload (member → maestro): the
// chat was not opened, with the reason on record. The member works
// in the current wake turn as the practical fallback and asks the
// owner to open the chat (team skill); this reply is what makes
// that visible to the maestro instead of silent.
type Unavailable struct {
	Topic      string     `json:"topic"`
	ReasonCode ReasonCode `json:"reason_code"`
	Detail     string     `json:"detail,omitempty"`
	TaskID     string     `json:"task_id,omitempty"`
}

func decodeStrict(payload []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("%w: trailing data after payload", ErrInvalidPayload)
	}
	return nil
}

func requireText(name, value string, max int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidPayload, name)
	}
	if len(value) > max {
		return fmt.Errorf("%w: %s is %d bytes, cap is %d", ErrInvalidPayload, name, len(value), max)
	}
	return nil
}

func optionalText(name, value string, max int) error {
	if len(value) > max {
		return fmt.Errorf("%w: %s is %d bytes, cap is %d", ErrInvalidPayload, name, len(value), max)
	}
	return nil
}

// validTaskID mirrors the envelope task_id shape: no spaces, no
// control characters, bounded length.
func validTaskID(taskID string) error {
	if taskID == "" {
		return nil
	}
	if len(taskID) > MaxTaskIDBytes {
		return fmt.Errorf("%w: task_id is %d bytes, cap is %d", ErrInvalidPayload, len(taskID), MaxTaskIDBytes)
	}
	for _, r := range taskID {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return fmt.Errorf("%w: invalid task_id %q", ErrInvalidPayload, taskID)
		}
	}
	return nil
}

// ParseOpen strictly decodes and validates a chat.open payload.
func ParseOpen(payload []byte) (Open, error) {
	var open Open
	if err := decodeStrict(payload, &open); err != nil {
		return Open{}, err
	}
	if err := requireText("topic", open.Topic, MaxTopicBytes); err != nil {
		return Open{}, err
	}
	if err := requireText("purpose", open.Purpose, MaxPurposeBytes); err != nil {
		return Open{}, err
	}
	if err := validTaskID(open.TaskID); err != nil {
		return Open{}, err
	}
	return open, nil
}

// ParseOpened strictly decodes and validates a chat.opened payload.
func ParseOpened(payload []byte) (Opened, error) {
	var opened Opened
	if err := decodeStrict(payload, &opened); err != nil {
		return Opened{}, err
	}
	if err := requireText("topic", opened.Topic, MaxTopicBytes); err != nil {
		return Opened{}, err
	}
	if err := optionalText("chat_title", opened.ChatTitle, MaxChatTitleBytes); err != nil {
		return Opened{}, err
	}
	if err := optionalText("chat_id", opened.ChatID, MaxChatIDBytes); err != nil {
		return Opened{}, err
	}
	for _, r := range opened.ChatID {
		if unicode.IsControl(r) {
			return Opened{}, fmt.Errorf("%w: chat_id carries control characters", ErrInvalidPayload)
		}
	}
	if err := validTaskID(opened.TaskID); err != nil {
		return Opened{}, err
	}
	return opened, nil
}

// ParseUnavailable strictly decodes and validates a
// chat.unavailable payload. ReasonOther requires a detail: "other"
// without a sentence is silence with a code on it.
func ParseUnavailable(payload []byte) (Unavailable, error) {
	var unavailable Unavailable
	if err := decodeStrict(payload, &unavailable); err != nil {
		return Unavailable{}, err
	}
	if err := requireText("topic", unavailable.Topic, MaxTopicBytes); err != nil {
		return Unavailable{}, err
	}
	if !unavailable.ReasonCode.Valid() {
		return Unavailable{}, fmt.Errorf("%w: unknown reason_code %q", ErrInvalidPayload, unavailable.ReasonCode)
	}
	if err := optionalText("detail", unavailable.Detail, MaxDetailBytes); err != nil {
		return Unavailable{}, err
	}
	if unavailable.ReasonCode == ReasonOther && strings.TrimSpace(unavailable.Detail) == "" {
		return Unavailable{}, fmt.Errorf("%w: reason_code other requires a detail", ErrInvalidPayload)
	}
	if err := validTaskID(unavailable.TaskID); err != nil {
		return Unavailable{}, err
	}
	return unavailable, nil
}

// TaskIDOf extracts the payload task binding for envelope/payload
// agreement checks. The payload must already have passed
// ValidatePayload; a parse failure here returns "".
func TaskIDOf(typ protocol.MessageType, payload []byte) string {
	switch typ {
	case protocol.MessageChatOpen:
		open, err := ParseOpen(payload)
		if err == nil {
			return open.TaskID
		}
	case protocol.MessageChatOpened:
		opened, err := ParseOpened(payload)
		if err == nil {
			return opened.TaskID
		}
	case protocol.MessageChatUnavailable:
		unavailable, err := ParseUnavailable(payload)
		if err == nil {
			return unavailable.TaskID
		}
	}
	return ""
}

// IsChatType reports whether typ is one of the chat.* types.
func IsChatType(typ protocol.MessageType) bool {
	switch typ {
	case protocol.MessageChatOpen, protocol.MessageChatOpened, protocol.MessageChatUnavailable:
		return true
	}
	return false
}

// ValidatePayload validates a payload if its type is a chat type;
// other types belong to their own schemas and pass. Both send paths
// and both receive paths call this.
func ValidatePayload(typ protocol.MessageType, payload []byte) error {
	var err error
	switch typ {
	case protocol.MessageChatOpen:
		_, err = ParseOpen(payload)
	case protocol.MessageChatOpened:
		_, err = ParseOpened(payload)
	case protocol.MessageChatUnavailable:
		_, err = ParseUnavailable(payload)
	}
	return err
}
