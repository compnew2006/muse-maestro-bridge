// Package memory is the RoMem-lite minimum (ADR-0002): the strict
// payload shapes for memory.ask / memory.answer / memory.decline, the
// scope-visibility rule for a scoped insight, and the citation
// extraction that lets the maestro measure whether scoped answers
// are actually reused in later work.
//
// What this package can and cannot enforce, stated plainly: payloads
// travel sealed to the recipient, so structure is validated at the
// two ends that can read them — the sender before sealing and the
// recipient after opening. The maestro relay sees metadata only and
// records collaboration traces from it (internal/store). Strict
// decoding rejects any field outside the scoped-insight shape (a
// raw_record / records / transcript field cannot ride along) and
// size caps keep an answer an insight, not a dump. Neither can
// detect raw content pasted into the answer text itself: protecting
// the raw pool remains a skill agreement, not a technical guarantee
// (ADR-0002), and nothing here claims otherwise.
package memory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
)

// ErrInvalidPayload marks a memory payload that fails the strict
// scoped-insight shape: answered with a clear note at whichever end can read
// it, audited as a rejection, never queued as work.
var ErrInvalidPayload = errors.New("memory: invalid payload")

// Payload size caps. An insight is a summary; anything larger is a
// dump wearing an answer's clothes and is not accepted at both ends.
const (
	MaxQuestionBytes  = 2000
	MaxWhyBytes       = 1000
	MaxAnswerBytes    = 4000
	MaxSourceBytes    = 500
	MaxCitedInsights  = 32
	maxSubteamMembers = 32
	maxIDBytes        = 128
)

// Confidence labels an answer's strength honestly: how strong the
// source is, not how helpful the answerer wants to be.
type Confidence string

const (
	ConfidenceLow    Confidence = "low"
	ConfidenceMedium Confidence = "medium"
	ConfidenceHigh   Confidence = "high"
)

func (c Confidence) Valid() bool {
	switch c {
	case ConfidenceLow, ConfidenceMedium, ConfidenceHigh:
		return true
	}
	return false
}

// RefuseReason is deliberately a closed, generic set: a decline
// must not leak what it is protecting through a free-text reason.
type RefuseReason string

const (
	RefuseSensitive     RefuseReason = "sensitive"
	RefuseOutOfScope    RefuseReason = "out_of_scope"
	RefuseUnknown       RefuseReason = "unknown"
	RefuseOwnerExcluded RefuseReason = "owner_excluded"
)

func (r RefuseReason) Valid() bool {
	switch r {
	case RefuseSensitive, RefuseOutOfScope, RefuseUnknown, RefuseOwnerExcluded:
		return true
	}
	return false
}

// Ask is a memory.ask payload: a specific question and why the
// asker needs it, optionally bound to the task it serves.
type Ask struct {
	Question  string `json:"question"`
	WhyNeeded string `json:"why_needed"`
	TaskID    string `json:"task_id,omitempty"`
}

// Answer is a memory.answer payload: a scoped insight, never a raw
// record. AskID is the envelope ID of the memory.ask it answers, so
// the pair can be correlated and the answer cited later by its own
// envelope ID. Subteam names the members a subteam-scoped insight
// may spread to; it is required for that scope and outside the agreed scope for
// narrower ones, so a pairwise answer cannot smuggle a wider list.
type Answer struct {
	AskID      string         `json:"ask_id"`
	Answer     string         `json:"answer"`
	Source     string         `json:"source"`
	Date       string         `json:"date"` // YYYY-MM-DD, the source's date
	Confidence Confidence     `json:"confidence"`
	Scope      protocol.Scope `json:"scope"`
	Subteam    []string       `json:"subteam,omitempty"`
}

// Decline is a memory.decline payload: a designed, normal path, with
// a generic reason only.
type Decline struct {
	AskID  string       `json:"ask_id"`
	Reason RefuseReason `json:"reason"`
}

func decodeStrict(payload []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("memory: invalid payload: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fmt.Errorf("memory: trailing data after payload")
	}
	return nil
}

func requireText(name, value string, max int) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("memory: %s is required", name)
	}
	if len(value) > max {
		return fmt.Errorf("memory: %s is %d bytes, cap is %d", name, len(value), max)
	}
	return nil
}

func requireID(name, value string) error {
	if strings.TrimSpace(value) == "" || len(value) > maxIDBytes {
		return fmt.Errorf("memory: %s must be a non-empty id of at most %d bytes", name, maxIDBytes)
	}
	return nil
}

// ParseAsk strictly decodes and validates a memory.ask payload.
func ParseAsk(payload []byte) (Ask, error) {
	var ask Ask
	if err := decodeStrict(payload, &ask); err != nil {
		return Ask{}, err
	}
	if err := requireText("question", ask.Question, MaxQuestionBytes); err != nil {
		return Ask{}, err
	}
	if err := requireText("why_needed", ask.WhyNeeded, MaxWhyBytes); err != nil {
		return Ask{}, err
	}
	if ask.TaskID != "" {
		if err := requireID("task_id", ask.TaskID); err != nil {
			return Ask{}, err
		}
	}
	return ask, nil
}

// ParseAnswer strictly decodes and validates a memory.answer
// payload against the envelope scope it travels under: the insight
// scope declared inside must match the envelope, so neither end can
// quietly widen or narrow what the trace log recorded. now bounds
// the source date (a future-dated source is a fabrication signal);
// one day of slack absorbs timezone edges.
func ParseAnswer(payload []byte, envelopeScope protocol.Scope, now time.Time) (Answer, error) {
	var ans Answer
	if err := decodeStrict(payload, &ans); err != nil {
		return Answer{}, err
	}
	if err := requireID("ask_id", ans.AskID); err != nil {
		return Answer{}, err
	}
	if err := requireText("answer", ans.Answer, MaxAnswerBytes); err != nil {
		return Answer{}, err
	}
	if err := requireText("source", ans.Source, MaxSourceBytes); err != nil {
		return Answer{}, err
	}
	date, err := time.Parse("2006-01-02", ans.Date)
	if err != nil {
		return Answer{}, fmt.Errorf("memory: date %q is not YYYY-MM-DD", ans.Date)
	}
	if !now.IsZero() && date.After(now.UTC().AddDate(0, 0, 1)) {
		return Answer{}, fmt.Errorf("memory: date %q is in the future", ans.Date)
	}
	if !ans.Confidence.Valid() {
		return Answer{}, fmt.Errorf("memory: unknown confidence %q", ans.Confidence)
	}
	if !ans.Scope.Valid() {
		return Answer{}, fmt.Errorf("memory: unknown scope %q", ans.Scope)
	}
	if ans.Scope != envelopeScope {
		return Answer{}, fmt.Errorf("memory: answer scope %q does not match envelope scope %q",
			ans.Scope, envelopeScope)
	}
	if ans.Scope == protocol.ScopeSubteam {
		if len(ans.Subteam) == 0 || len(ans.Subteam) > maxSubteamMembers {
			return Answer{}, fmt.Errorf("memory: subteam scope must name 1-%d members", maxSubteamMembers)
		}
		seen := make(map[string]bool, len(ans.Subteam))
		for _, member := range ans.Subteam {
			if !protocol.ValidMemberName(member) {
				return Answer{}, fmt.Errorf("memory: subteam member %q is not a member name", member)
			}
			if seen[member] {
				return Answer{}, fmt.Errorf("memory: subteam member %q listed twice", member)
			}
			seen[member] = true
		}
	} else if len(ans.Subteam) > 0 {
		return Answer{}, fmt.Errorf("memory: %s scope must not carry a subteam list", ans.Scope)
	}
	return ans, nil
}

// ParseRefuse strictly decodes and validates a memory.decline payload.
func ParseRefuse(payload []byte) (Decline, error) {
	var ref Decline
	if err := decodeStrict(payload, &ref); err != nil {
		return Decline{}, err
	}
	if err := requireID("ask_id", ref.AskID); err != nil {
		return Decline{}, err
	}
	if !ref.Reason.Valid() {
		return Decline{}, fmt.Errorf("memory: unknown decline reason %q", ref.Reason)
	}
	return ref, nil
}

// ValidatePayload validates a payload if its type is a memory type;
// other types belong to their own schemas (Task 7/8) and pass. Both
// send paths and the client receive path call this, so a malformed
// or raw-carrying memory payload is answered with a clear note at whichever
// end can read it.
func ValidatePayload(typ protocol.MessageType, scope protocol.Scope, payload []byte, now time.Time) error {
	var err error
	switch typ {
	case protocol.MessageMemoryAsk:
		_, err = ParseAsk(payload)
	case protocol.MessageMemoryAnswer:
		_, err = ParseAnswer(payload, scope, now)
	case protocol.MessageMemoryRefuse:
		_, err = ParseRefuse(payload)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPayload, err)
	}
	return nil
}

// CanView is the scope-visibility rule for a scoped insight:
// private reaches the asker only, pairwise the asker/answerer pair
// (a third member cannot view it), subteam the pair plus the named
// members. It governs onward sharing and citation; the bridge
// cannot stop a member pasting text onward — that limit is the
// skill agreement (ADR-0002), and this function is the rule the
// skill and the reuse measurement apply.
func CanView(scope protocol.Scope, answerer, asker, viewer string, subteam []string) bool {
	switch scope {
	case protocol.ScopePrivate:
		return viewer == asker
	case protocol.ScopePairwise:
		return viewer == asker || viewer == answerer
	case protocol.ScopeSubteam:
		if viewer == asker || viewer == answerer {
			return true
		}
		for _, member := range subteam {
			if viewer == member {
				return true
			}
		}
	}
	return false
}

// IsTraceType reports whether an envelope type leaves a
// collaboration trace at the maestro: memory exchanges and the
// handoff/review edges (assign, result, review request/verdict).
// Traces are metadata only — who handed what to whom, when, under
// which scope — never payload content.
func IsTraceType(typ protocol.MessageType) bool {
	switch typ {
	case protocol.MessageMemoryAsk, protocol.MessageMemoryAnswer, protocol.MessageMemoryRefuse,
		protocol.MessageTaskAssign, protocol.MessageTaskResult,
		protocol.MessageReviewRequest, protocol.MessageReviewVerdict:
		return true
	}
	return false
}

// CitedInsights extracts the optional cited_insights list (envelope
// IDs of memory.answer messages) from a task.result / review.verdict
// payload addressed to the maestro. This is the reuse instrument:
// an answer cited in later work counts as reused, an answer never
// cited counts as ignored, and the report comes before any insight
// distillation is built (ADR-0002). Only the citation list is read;
// the rest of the payload belongs to the task/review schemas.
func CitedInsights(payload []byte) (ids []string, present bool, err error) {
	var probe struct {
		CitedInsights *[]string `json:"cited_insights"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return nil, false, fmt.Errorf("memory: payload is not a JSON object: %w", err)
	}
	if probe.CitedInsights == nil {
		return nil, false, nil
	}
	raw := *probe.CitedInsights
	if len(raw) > MaxCitedInsights {
		return nil, true, fmt.Errorf("memory: cited_insights has %d entries, cap is %d",
			len(raw), MaxCitedInsights)
	}
	seen := make(map[string]bool, len(raw))
	for _, id := range raw {
		if err := requireID("cited_insights entry", id); err != nil {
			return nil, true, err
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, true, nil
}
