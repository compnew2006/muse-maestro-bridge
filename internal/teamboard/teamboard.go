// Package teamboard is the team board payload contract (owner
// order 2026-12-15, ADR-0016): every confirmed member can see the
// team — names, roles, presence, and what task each member is
// currently working on (title, state, start time) — over the
// bridge, without sensitive details and without other members'
// results or evidence.
//
// A member asks with team.board_request (an empty request; the
// maestro already knows who is asking from the signed envelope)
// and the maestro answers that member only, sealed, with
// team.board. Direction is part of the contract: the request
// flows member -> maestro only, the board maestro -> member only;
// both services decline the reverse directions visibly. There is
// no unsolicited board send: presence and task changes show on
// the next request, so nobody is woken just because a teammate's
// state moved.
//
// What a board row may carry is deliberately small. A sensitive
// task appears as a plain sensitive marker with its state and
// start time but no title and no task id (ids can be descriptive
// too). Results, evidence, task briefs, classification reasons,
// sensitive actions, fingerprints, and keys never appear in a
// board payload — the strict shape below has no field that could
// hold them, and unknown fields are rejected at both ends.
package teamboard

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

// ErrInvalidPayload marks a team board payload that fails its
// strict shape or travels in a direction the contract does not
// allow.
var ErrInvalidPayload = errors.New("teamboard: invalid payload")

// Payload size caps. A board is a roster snapshot, not a task
// record. The row caps are sized so a fully maxed board fits one
// sealed envelope: at the caps below, the worst unescaped board is
// roughly 128 members x (~120 bytes of row + 8 tasks x ~490 bytes)
// ≈ 0.52 MB, inside the ~1 MB sealed-payload budget. JSON escaping
// (a title full of '<' grows sixfold) can still push a pathological
// board past the budget, so the caps are not the guarantee on
// their own: MaxBoardBytes is, enforced by Validate, MarshalBoard,
// and ParseBoard, and the maestro builder trims rows to fit it,
// counting what it omitted (Board.OmittedMembers,
// Member.OmittedTasks) instead of truncating silently. A title
// matches the task title cap the maestro already enforces at
// assignment.
const (
	MaxMembers        = 128
	MaxTasksPerMember = 8
	MaxTitleBytes     = 200
	MaxTaskIDBytes    = 128
	MaxStateBytes     = 64
	// MaxBoardBytes bounds one encoded board payload: the sealed
	// envelope payload budget (protocol.MaxPayloadBytes) minus the
	// AES-GCM tag the seal adds, so a board at this size still
	// seals into one envelope.
	MaxBoardBytes = protocol.MaxPayloadBytes - 16
)

// Presence values a board row can carry. They mirror the maestro
// presence states (present/stale/absent under the documented
// thresholds); the set is closed so a member never has to guess
// what a new word means.
const (
	PresencePresent = "present"
	PresenceStale   = "stale"
	PresenceAbsent  = "absent"
)

// ValidPresence reports whether p is a known presence value.
func ValidPresence(p string) bool {
	switch p {
	case PresencePresent, PresenceStale, PresenceAbsent:
		return true
	}
	return false
}

// Request is a team.board_request payload (member -> maestro).
// It is empty by design: the signed envelope already names the
// asking member, and there is nothing to scope or filter — every
// confirmed member sees the same board.
type Request struct{}

// CurrentTask is one task a member is currently working on, as
// shown to teammates. For a normal task: id, title, state, and
// when the work started. For a sensitive task Sensitive is true
// and TaskID and Title are empty — teammates see that the member
// is busy with sensitive work, and nothing about what it is.
// Withheld is the same empty shape for a non-sensitive task whose
// record does not fit the board shape (for example a task id with
// spaces, which task creation allows but the board id shape does
// not): the row degrades to a marker instead of poisoning every
// board. Reviewing marks a review seat the member still owes a
// verdict on, so a seated reviewer never looks free; StartedAt is
// then when the seat was asked. The sensitive and withheld rules
// apply to reviewing rows exactly as to executor rows.
type CurrentTask struct {
	TaskID    string     `json:"task_id,omitempty"`
	Title     string     `json:"title,omitempty"`
	State     string     `json:"state"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Sensitive bool       `json:"sensitive,omitempty"`
	Withheld  bool       `json:"withheld,omitempty"`
	Reviewing bool       `json:"reviewing,omitempty"`
}

// Member is one team board row: who the member is, their current
// role, whether they are around, and their current tasks (empty
// when they are free). OmittedTasks counts current tasks the row
// cap or the byte budget left out, so a trimmed row says so
// instead of looking complete.
type Member struct {
	Name         string        `json:"name"`
	Role         protocol.Role `json:"role"`
	Presence     string        `json:"presence"`
	CurrentTasks []CurrentTask `json:"current_tasks"`
	OmittedTasks int           `json:"omitted_tasks,omitempty"`
}

// Board is a team.board payload (maestro -> the asking member
// only): the confirmed, non-revoked roster at GeneratedAt.
// OmittedMembers counts confirmed members the row cap or the byte
// budget left out; zero means the roster shown is whole.
type Board struct {
	GeneratedAt    time.Time `json:"generated_at"`
	Members        []Member  `json:"members"`
	OmittedMembers int       `json:"omitted_members,omitempty"`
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

// ParseRequest strictly decodes a team.board_request payload.
// The only valid request is the empty object.
func ParseRequest(payload []byte) (Request, error) {
	var req Request
	if err := decodeStrict(payload, &req); err != nil {
		return Request{}, err
	}
	return req, nil
}

// MarshalRequest renders the empty request payload.
func MarshalRequest() []byte { return []byte(`{}`) }

// TaskRowFits reports whether a normal task's id and title fit
// the board shape. The maestro builder degrades a task that does
// not fit (an id with spaces, say, which task creation allows) to
// a withheld marker row instead of failing the whole board.
func TaskRowFits(taskID, title string) bool {
	if taskID == "" || validTaskID(taskID) != nil {
		return false
	}
	return strings.TrimSpace(title) != "" && len(title) <= MaxTitleBytes
}

func validTaskID(taskID string) error {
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

// Validate checks a board's shape and size: known roles and
// presence values, bounded rows, the sensitive/withheld rule — a
// sensitive or withheld row must carry no title and no task id,
// and a normal row must carry both, so a board can never
// half-hide a task or leak one by accident — and the encoded size
// against MaxBoardBytes, so a valid board always fits one sealed
// envelope.
func (b Board) Validate() error {
	if err := b.validateShape(); err != nil {
		return err
	}
	size, err := b.EncodedLen()
	if err != nil {
		return err
	}
	if size > MaxBoardBytes {
		return fmt.Errorf("%w: board encodes to %d bytes, cap is %d",
			ErrInvalidPayload, size, MaxBoardBytes)
	}
	return nil
}

func (b Board) validateShape() error {
	if b.GeneratedAt.IsZero() {
		return fmt.Errorf("%w: generated_at is required", ErrInvalidPayload)
	}
	if b.OmittedMembers < 0 {
		return fmt.Errorf("%w: omitted_members is %d", ErrInvalidPayload, b.OmittedMembers)
	}
	if len(b.Members) > MaxMembers {
		return fmt.Errorf("%w: %d members, cap is %d", ErrInvalidPayload, len(b.Members), MaxMembers)
	}
	seen := make(map[string]bool, len(b.Members))
	for _, member := range b.Members {
		if !protocol.ValidMemberName(member.Name) {
			return fmt.Errorf("%w: invalid member name %q", ErrInvalidPayload, member.Name)
		}
		if seen[member.Name] {
			return fmt.Errorf("%w: duplicate member %q", ErrInvalidPayload, member.Name)
		}
		seen[member.Name] = true
		if !member.Role.Valid() {
			return fmt.Errorf("%w: member %q has unknown role %q", ErrInvalidPayload, member.Name, member.Role)
		}
		if !ValidPresence(member.Presence) {
			return fmt.Errorf("%w: member %q has unknown presence %q", ErrInvalidPayload, member.Name, member.Presence)
		}
		if member.OmittedTasks < 0 {
			return fmt.Errorf("%w: member %q omitted_tasks is %d",
				ErrInvalidPayload, member.Name, member.OmittedTasks)
		}
		if len(member.CurrentTasks) > MaxTasksPerMember {
			return fmt.Errorf("%w: member %q has %d current tasks, cap is %d",
				ErrInvalidPayload, member.Name, len(member.CurrentTasks), MaxTasksPerMember)
		}
		for _, current := range member.CurrentTasks {
			if strings.TrimSpace(current.State) == "" || len(current.State) > MaxStateBytes {
				return fmt.Errorf("%w: member %q has a current task with invalid state %q",
					ErrInvalidPayload, member.Name, current.State)
			}
			for _, r := range current.State {
				if unicode.IsControl(r) || unicode.IsSpace(r) {
					return fmt.Errorf("%w: invalid task state %q", ErrInvalidPayload, current.State)
				}
			}
			if current.Sensitive && current.Withheld {
				return fmt.Errorf("%w: task for %q is both sensitive and withheld",
					ErrInvalidPayload, member.Name)
			}
			if current.Sensitive || current.Withheld {
				if current.TaskID != "" || current.Title != "" {
					return fmt.Errorf("%w: sensitive/withheld task for %q carries a title or task id",
						ErrInvalidPayload, member.Name)
				}
				continue
			}
			if current.TaskID == "" {
				return fmt.Errorf("%w: current task for %q has no task_id", ErrInvalidPayload, member.Name)
			}
			if err := validTaskID(current.TaskID); err != nil {
				return err
			}
			if strings.TrimSpace(current.Title) == "" || len(current.Title) > MaxTitleBytes {
				return fmt.Errorf("%w: current task %q has an invalid title", ErrInvalidPayload, current.TaskID)
			}
		}
	}
	return nil
}

// ParseBoard strictly decodes and validates a team.board payload.
func ParseBoard(payload []byte) (Board, error) {
	if len(payload) > MaxBoardBytes {
		return Board{}, fmt.Errorf("%w: board payload is %d bytes, cap is %d",
			ErrInvalidPayload, len(payload), MaxBoardBytes)
	}
	var board Board
	if err := decodeStrict(payload, &board); err != nil {
		return Board{}, err
	}
	if err := board.Validate(); err != nil {
		return Board{}, err
	}
	board.normalize()
	return board, nil
}

// normalize makes empty lists present so readers never distinguish
// "no tasks" spellings.
func (b *Board) normalize() {
	if b.Members == nil {
		b.Members = []Member{}
	}
	for i := range b.Members {
		if b.Members[i].CurrentTasks == nil {
			b.Members[i].CurrentTasks = []CurrentTask{}
		}
	}
}

// EncodedLen is the board's encoded size in bytes, without the
// MaxBoardBytes rejection: the maestro builder measures with it
// while trimming a board down to the budget.
func (b Board) EncodedLen() (int, error) {
	b.normalize()
	if err := b.validateShape(); err != nil {
		return 0, err
	}
	payload, err := json.Marshal(b)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	return len(payload), nil
}

// MarshalBoard validates and renders a board payload. Member and
// task lists are always present (possibly empty) so the shape a
// reader sees never depends on how the board was built.
func MarshalBoard(board Board) ([]byte, error) {
	board.normalize()
	if err := board.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(board)
}

// IsTeamBoardType reports whether typ is one of the team.board*
// types.
func IsTeamBoardType(typ protocol.MessageType) bool {
	switch typ {
	case protocol.MessageTeamBoardRequest, protocol.MessageTeamBoard:
		return true
	}
	return false
}

// Render prints the board rows for the CLIs (`client team`,
// `maestro team`), one member per block, so both surfaces describe
// the same board the same way — including what was omitted, review
// seats, and sensitive/withheld markers.
func Render(board Board) string {
	var out strings.Builder
	for _, member := range board.Members {
		fmt.Fprintf(&out, "%s role=%s presence=%s\n", member.Name, member.Role, member.Presence)
		if len(member.CurrentTasks) == 0 && member.OmittedTasks == 0 {
			out.WriteString("  current task: none\n")
			continue
		}
		for _, current := range member.CurrentTasks {
			started := "unknown"
			if current.StartedAt != nil {
				started = current.StartedAt.Format(time.RFC3339)
			}
			label := "current task"
			if current.Reviewing {
				label = "reviewing task"
			}
			switch {
			case current.Sensitive:
				fmt.Fprintf(&out, "  %s: sensitive work (details stay with the member) state=%s started=%s\n",
					label, current.State, started)
			case current.Withheld:
				fmt.Fprintf(&out, "  %s: details withheld (task record does not fit the board shape) state=%s started=%s\n",
					label, current.State, started)
			default:
				fmt.Fprintf(&out, "  %s: %s %q state=%s started=%s\n",
					label, current.TaskID, current.Title, current.State, started)
			}
		}
		if member.OmittedTasks > 0 {
			fmt.Fprintf(&out, "  +%d more current task(s) not shown (board size limit)\n",
				member.OmittedTasks)
		}
	}
	if board.OmittedMembers > 0 {
		fmt.Fprintf(&out, "+%d more member(s) not shown (board size limit)\n",
			board.OmittedMembers)
	}
	return out.String()
}

// ValidatePayload validates a payload if its type is a team board
// type; other types belong to their own schemas and pass. Both
// send paths and both receive paths call this.
func ValidatePayload(typ protocol.MessageType, payload []byte) error {
	var err error
	switch typ {
	case protocol.MessageTeamBoardRequest:
		_, err = ParseRequest(payload)
	case protocol.MessageTeamBoard:
		_, err = ParseBoard(payload)
	}
	return err
}
