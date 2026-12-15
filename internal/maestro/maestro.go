// Package maestro is the maestro service: it routes signed
// protocol envelopes between members through the owner-owned
// mailbox relay (ADR-0005), on top of the durable store (roster,
// queue, hash-chained audit). The maestro decides and records; the
// mailbox only transports. Mail is durably queued before it is
// relayed and before the inbound mailbox message is acked, so a
// crash at any point redelivers instead of losing — and envelope
// dedup makes redelivery safe.
package maestro

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wakilmesh/internal/chat"
	"wakilmesh/internal/evidence"
	"wakilmesh/internal/files"
	"wakilmesh/internal/memory"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
	"wakilmesh/internal/teamboard"
)

// AlertSink receives newly raised alerts for immediate surfacing in
// the owner chat. Alerts are always persisted first; the sink is
// the fast path, the store is the record.
type AlertSink interface {
	Notify(ctx context.Context, alert store.Alert) error
}

// AlertSinkFunc adapts a function to AlertSink.
type AlertSinkFunc func(ctx context.Context, alert store.Alert) error

func (f AlertSinkFunc) Notify(ctx context.Context, alert store.Alert) error {
	return f(ctx, alert)
}

// Config tunes the service. Zero values get the defaults noted.
// Operational retention durations stay zero (keep forever for
// those classes) until the owner sets them; task evidence has
// its own finite default policy with warning (ADR-0013), read
// from the store, not from here.
type Config struct {
	Name                string // maestro member name, default "maestro"
	PollInterval        time.Duration
	AlertInterval       time.Duration
	AbsenceThreshold    time.Duration // member unseen longer → alert
	QueueDepthThreshold int           // unacked per member above → alert
	RenotifyInterval    time.Duration // min gap between repeat alerts
	AnchorInterval      time.Duration // audit anchor export cadence
	BackupInterval      time.Duration // 0 = manual only
	BackupDir           string
	BackupKeep          int
	Retention           store.RetentionPolicy
	RetentionInterval   time.Duration
	// Task lifecycle timeouts (Task 7): assigned-unaccepted,
	// progress silence, heartbeat silence, and how recently a
	// member must have been seen to receive available-queue work.
	TaskAcceptTimeout       time.Duration
	TaskProgressTimeout     time.Duration
	TaskHeartbeatTimeout    time.Duration
	TaskAvailableSeenWithin time.Duration
	// PresenceStaleWithin bounds the stale presence state: seen
	// within TaskAvailableSeenWithin is present (the dispatch
	// window), within PresenceStaleWithin is stale, older is
	// absent. See presence.go.
	PresenceStaleWithin time.Duration
	Now                 func() time.Time
	Logger              *slog.Logger
}

func (c *Config) defaults() {
	if c.Name == "" {
		c.Name = "maestro"
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 5 * time.Second
	}
	if c.AlertInterval <= 0 {
		c.AlertInterval = time.Minute
	}
	if c.AbsenceThreshold <= 0 {
		c.AbsenceThreshold = 10 * time.Minute
	}
	if c.QueueDepthThreshold <= 0 {
		c.QueueDepthThreshold = 50
	}
	if c.RenotifyInterval <= 0 {
		c.RenotifyInterval = time.Hour
	}
	if c.AnchorInterval <= 0 {
		c.AnchorInterval = 24 * time.Hour
	}
	if c.BackupKeep <= 0 {
		c.BackupKeep = 7
	}
	if c.RetentionInterval <= 0 {
		c.RetentionInterval = 24 * time.Hour
	}
	if c.TaskAcceptTimeout <= 0 {
		c.TaskAcceptTimeout = 15 * time.Minute
	}
	if c.TaskProgressTimeout <= 0 {
		c.TaskProgressTimeout = 30 * time.Minute
	}
	if c.TaskHeartbeatTimeout <= 0 {
		c.TaskHeartbeatTimeout = 10 * time.Minute
	}
	if c.TaskAvailableSeenWithin <= 0 {
		c.TaskAvailableSeenWithin = 15 * time.Minute
	}
	if c.PresenceStaleWithin <= c.TaskAvailableSeenWithin {
		c.PresenceStaleWithin = time.Hour
		if c.PresenceStaleWithin <= c.TaskAvailableSeenWithin {
			c.PresenceStaleWithin = 4 * c.TaskAvailableSeenWithin
		}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// Service is the running maestro. identity is the maestro's private
// identity (decrypts joins/heartbeats, seals outbound mail); it
// never leaves this account. mailbox may be nil for local-only use
// (tests, CLI queue inspection): routing then queues durably and
// forwarding waits for a configured relay.
type Service struct {
	store    *store.Store
	identity *protocol.Identity
	mailbox  *MailboxClient
	cfg      Config
	sink     AlertSink
	// sendMu serializes SendAsMaestro so an in-process retry cannot
	// race its own first attempt past the dedup lookup. A retry
	// from another process (CLI beside serve) is absorbed by the
	// conflict re-lookup in SendAsMaestro instead.
	sendMu sync.Mutex
	// teamBoardAnswered is the last full team-board answer time
	// per canonical member, for request coalescing (ADR-0016).
	// In-memory only: a maestro restart simply allows one fresh
	// answer per member again.
	teamBoardMu       sync.Mutex
	teamBoardAnswered map[string]time.Time
}

// NewService wires the service and verifies the maestro identity is
// registered on the roster with the maestro role.
func NewService(st *store.Store, identity *protocol.Identity, mailbox *MailboxClient, cfg Config, sink AlertSink) (*Service, error) {
	cfg.defaults()
	if identity == nil {
		return nil, errors.New("maestro: nil identity")
	}
	if identity.Member() != cfg.Name {
		return nil, fmt.Errorf("maestro: identity is %q, service name is %q", identity.Member(), cfg.Name)
	}
	member, ok, err := st.GetMember(cfg.Name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("maestro: %q is not on the roster; run init first", cfg.Name)
	}
	if member.CurrentRole != protocol.RoleMaestro {
		return nil, fmt.Errorf("maestro: %q current role is %q, not maestro", cfg.Name, member.CurrentRole)
	}
	if member.Fingerprint != identity.Fingerprint() {
		return nil, errors.New("maestro: identity keys do not match the roster fingerprint")
	}
	return &Service{store: st, identity: identity, mailbox: mailbox, cfg: cfg, sink: sink}, nil
}

// Store exposes the durable store for CLI/owner operations.
func (s *Service) Store() *store.Store { return s.store }

// Name returns the maestro member name.
func (s *Service) Name() string { return s.cfg.Name }

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// canonical resolves a possibly renamed-away name to the current
// roster name (ADR-0011). Unknown names pass through unchanged so
// the store gate does not accept them as unknown, never silently rerouted.
func (s *Service) canonical(name string) string {
	resolved, _, err := s.store.ResolveMemberName(name)
	if err != nil {
		return name
	}
	return resolved
}

// Join processes a sealed member.announce join envelope: decrypt,
// redeem the invite and register pending owner confirmation,
// atomically in the store.
func (s *Service) Join(env protocol.Envelope) (store.Member, error) {
	payload, err := protocol.OpenJoin(env, s.identity)
	if err != nil {
		_ = s.store.RejectUndecodable(env.From, "join_open_failed", s.now())
		return store.Member{}, fmt.Errorf("%w: %v", store.ErrJoinRejected, err)
	}
	member, err := s.store.JoinMember(payload, s.now())
	if err != nil {
		return store.Member{}, err
	}
	s.cfg.Logger.Info("member joined, pending owner fingerprint confirmation",
		"member", member.Name, "fingerprint", member.Fingerprint)
	return member, nil
}

// SubmitResult reports one routed envelope.
type SubmitResult struct {
	Duplicate bool
	QueueSeq  int64
	// TaskOutcome is set when a task accept/progress/result
	// envelope applied its lifecycle transition in the accept
	// transaction.
	TaskOutcome *store.TaskOutcome
	// FileOutcome is set when a file manifest/chunk applied.
	FileOutcome *store.FileOutcome
	// EffectOutcome is set when an effect proposal/confirmation
	// was decided (ADR-0009).
	EffectOutcome *store.EffectOutcome
	Forwarded     int   // items relayed to the mailbox by this submit
	Redelivered   int   // unacked items re-offered on announce
	ForwardErr    error // relay failed; mail stays durably queued
}

// Submit routes one envelope: joins register, heartbeats touch
// last-seen and ack delivered mail, announces refresh the roster
// and trigger redelivery of unacked mail, everything else is
// verified, deduped, durably queued for its recipient, and relayed
// through the mailbox. Verification and rejection auditing happen
// in the store accept gate.
func (s *Service) Submit(ctx context.Context, env protocol.Envelope) (SubmitResult, error) {
	now := s.now()
	if (env.Type == protocol.MessageMemberAnnounce || env.Type == protocol.MessageHeartbeat) &&
		env.To != s.cfg.Name {
		_ = s.store.RejectUndecodable(env.From, "announce_or_heartbeat_not_to_maestro", now)
		return SubmitResult{}, fmt.Errorf("%w: %s addressed to %q, not the maestro",
			store.ErrJoinRejected, env.Type, env.To)
	}
	switch {
	case env.Type == protocol.MessageMemberAnnounce && env.Encrypted:
		if _, err := s.Join(env); err != nil {
			return SubmitResult{}, err
		}
		return SubmitResult{}, nil
	case env.Type == protocol.MessageMemberAnnounce:
		return s.submitAnnounce(ctx, env, now)
	case env.Type == protocol.MessageHeartbeat && env.To == s.cfg.Name:
		return s.submitHeartbeat(ctx, env, now)
	default:
		// Task lifecycle direction is part of the record: only the
		// maestro assigns, and accept/progress/result come back to
		// the maestro. Lifecycle mail in any other direction would
		// move work off-record, so it is answered with a clear note.
		if (env.Type == protocol.MessageTaskAssign || env.Type == protocol.MessageReviewRequest) &&
			env.From != s.cfg.Name {
			_ = s.store.RejectUndecodable(env.From, "task_assign_not_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: %s from %q, only the maestro assigns and opens review",
				task.ErrInvalidPayload, env.Type, env.From)
		}
		// Side-chat direction: only the maestro asks a member to
		// open a chat, and the opened/unavailable replies come
		// back to the maestro alone — a reply to another member
		// would hide unavailability from the record.
		if env.Type == protocol.MessageChatOpen && (env.From != s.cfg.Name || env.To == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "chat_open_not_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: chat.open from %q to %q, only the maestro asks a member for a side chat",
				chat.ErrInvalidPayload, env.From, env.To)
		}
		if (env.Type == protocol.MessageChatOpened || env.Type == protocol.MessageChatUnavailable) &&
			(env.To != s.cfg.Name || env.From == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "chat_reply_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: %s from %q to %q; chat replies go to the maestro only",
				chat.ErrInvalidPayload, env.Type, env.From, env.To)
		}
		// Effects-monitor direction (ADR-0009): proposals and
		// confirmations come from members to the maestro;
		// decisions are maestro-originated only. Anything else
		// would move an effect decision off-record.
		if (env.Type == protocol.MessageEffectPropose || env.Type == protocol.MessageEffectConfirm) &&
			(env.To != s.cfg.Name || env.From == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "effect_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: %s from %q to %q; effect proposals go to the maestro",
				task.ErrInvalidPayload, env.Type, env.From, env.To)
		}
		if env.Type == protocol.MessageEffectDecision && env.From != s.cfg.Name {
			_ = s.store.RejectUndecodable(env.From, "effect_decision_not_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: effect.decision from %q; only the maestro decides effects",
				task.ErrInvalidPayload, env.From)
		}
		if isTaskLifecycleReply(env.Type) && (env.To != s.cfg.Name || env.From == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "task_lifecycle_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: %s from %q to %q; lifecycle replies go to the maestro",
				task.ErrInvalidPayload, env.Type, env.From, env.To)
		}
		// Verdicts travel reviewer → maestro only. A verdict
		// addressed to another reviewer would break independence
		// before that reviewer records their own, so it is not accepted
		// here and never relayed.
		if env.Type == protocol.MessageReviewVerdict && (env.To != s.cfg.Name || env.From == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "review_verdict_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: review.verdict from %q to %q; verdicts go to the maestro only",
				task.ErrInvalidPayload, env.From, env.To)
		}
		// File direction (Task 10): uploads/requests to the
		// maestro only; distribution is maestro-originated through
		// SendArtifact, never a member relay.
		if isFileType(env.Type) && env.To != s.cfg.Name &&
			!(env.From == s.cfg.Name && env.Type != protocol.MessageFileRequest) {
			_ = s.store.RejectUndecodable(env.From, "file_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: %s from %q to %q; files go through the maestro canonical home",
				files.ErrInvalidPayload, env.Type, env.From, env.To)
		}
		// Evidence deletion direction (ADR-0013): orders are
		// maestro → member only, acknowledgements member →
		// maestro only. Anything else is not accepted and never
		// routed, so no member can order another member (or the
		// maestro) to delete evidence.
		if env.Type == protocol.MessageEvidenceDelete &&
			(env.From != s.cfg.Name || env.To == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "evidence_delete_not_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: evidence.delete from %q to %q; deletion orders come from the maestro only",
				evidence.ErrInvalidPayload, env.From, env.To)
		}
		if env.Type == protocol.MessageEvidenceDeleted &&
			(env.To != s.cfg.Name || env.From == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "evidence_deleted_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: evidence.deleted from %q to %q; deletion acknowledgements go to the maestro only",
				evidence.ErrInvalidPayload, env.From, env.To)
		}
		// Team board direction (ADR-0016): a member asks the
		// maestro, and the maestro answers the asking member
		// only. A board from a member, or a request to another
		// member, would put a roster snapshot off-record.
		if env.Type == protocol.MessageTeamBoardRequest &&
			(env.To != s.cfg.Name || env.From == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "team_board_request_not_to_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: team.board_request from %q to %q; board requests go to the maestro only",
				teamboard.ErrInvalidPayload, env.From, env.To)
		}
		if env.Type == protocol.MessageTeamBoard &&
			(env.From != s.cfg.Name || env.To == s.cfg.Name) {
			_ = s.store.RejectUndecodable(env.From, "team_board_not_maestro", now)
			return SubmitResult{}, fmt.Errorf("%w: team.board from %q to %q; the board comes from the maestro only",
				teamboard.ErrInvalidPayload, env.From, env.To)
		}
		// Relayed owner override is maestro-originated and
		// recorded before sending (RelayOwnerOverride): an
		// override from a member, or one the record does not
		// hold, is not accepted and never routed.
		if env.Type == protocol.MessageOwnerOverride {
			if env.From != s.cfg.Name || env.To == s.cfg.Name {
				_ = s.store.RejectUndecodable(env.From, "owner_override_not_maestro", now)
				return SubmitResult{}, fmt.Errorf("%w: owner.override from %q to %q; only the maestro relays owner intervention",
					task.ErrInvalidPayload, env.From, env.To)
			}
			recorded, err := s.store.HasRecordedOverride(env.ID)
			if err != nil {
				return SubmitResult{}, err
			}
			if !recorded {
				_ = s.store.RejectUndecodable(env.From, "owner_override_unrecorded", now)
				return SubmitResult{}, fmt.Errorf("%w: owner.override %s has no recorded override event; use owner-override",
					task.ErrInvalidPayload, env.ID)
			}
		}
		// Mail addressed to the maestro itself is mail the maestro
		// can open: memory and task payloads are validated here
		// (the relay path for peer mail stays sealed and
		// metadata-only), and cited_insights are extracted for the
		// reuse measurement. Extraction only reads: citation
		// traces and the task lifecycle transition are recorded by
		// the store inside the accept transaction, after
		// authentication and dedup, so they land exactly once and
		// never under a forged name.
		var opts store.AcceptOptions
		if env.To == s.cfg.Name {
			inspected, err := s.inspectLocalPayload(env, now)
			if err != nil {
				return SubmitResult{}, err
			}
			opts = inspected
		}
		wire, err := protocol.Encode(env)
		if err != nil {
			return SubmitResult{}, err
		}
		relay := env.To != s.cfg.Name
		accepted, err := s.store.AcceptEnvelopeWithOptions(env, wire, true, relay, opts, now)
		if err != nil {
			return SubmitResult{}, err
		}
		result := SubmitResult{Duplicate: accepted.Duplicate, QueueSeq: accepted.QueueSeq,
			TaskOutcome: accepted.TaskOutcome, FileOutcome: accepted.FileOutcome,
			EffectOutcome: accepted.EffectOutcome}
		if !accepted.Duplicate {
			// Presence: any authenticated envelope from a member
			// refreshes last-seen (never the announce/heartbeat
			// stamps, and never on a duplicate redelivery, which
			// a relay could replay). The maestro's own mail does
			// not make the maestro "present".
			if env.From != s.cfg.Name {
				if err := s.store.TouchMember(s.canonical(env.From), "", nil, now); err != nil {
					s.cfg.Logger.Warn("presence activity touch", "member", env.From, "error", err)
				}
			}
			if env.Type == protocol.MessageChatUnavailable {
				// Unavailability may need the owner to open the
				// chat: persisted alert, never silent. The reply
				// itself stays queued for the maestro as record.
				if payload, err := env.OpenPayload(s.identity); err == nil {
					if unavailable, err := chat.ParseUnavailable(payload); err == nil {
						s.raiseAlert(ctx, "chat_unavailable", s.canonical(env.From), fmt.Sprintf(
							"member %s could not open side chat %q (%s): %s",
							env.From, unavailable.Topic, unavailable.ReasonCode, unavailable.Detail))
					}
				}
			}
			s.afterTaskOutcome(ctx, env, accepted.TaskOutcome)
			s.afterFileOutcome(ctx, env, accepted.FileOutcome)
			s.afterEffectOutcome(ctx, env, accepted.EffectOutcome)
			if env.Type == protocol.MessageFileRequest {
				s.handleFileRequest(ctx, env)
			}
			if env.Type == protocol.MessageTeamBoardRequest {
				s.handleTeamBoardRequest(ctx, env)
			}
		} else if env.Type == protocol.MessageFileManifest {
			s.renotifyAllocation(ctx, env)
		} else if env.Type == protocol.MessageFileRequest {
			s.handleFileRequest(ctx, env)
		} else if env.Type == protocol.MessageTeamBoardRequest {
			// A duplicate request re-offers the original board
			// answer (idempotency-keyed, no second copy): the
			// member may have missed the first one.
			s.handleTeamBoardRequest(ctx, env)
		} else if env.Type == protocol.MessageTaskAccept {
			// A redelivered accept re-offers the confirmation
			// (idempotency-keyed, so no second copy queues): the
			// member may have missed the first notice.
			if t, found, err := s.store.GetTask(env.TaskID); err == nil && found &&
				t.State == store.TaskRunning && t.Assignee == s.canonical(env.From) {
				s.notifyMember(ctx, env.From, "task_accept_confirmed", env.TaskID,
					fmt.Sprintf("task %s is yours and running; you are the recorded assignee", env.TaskID),
					"task-notice:"+env.ID+":task_accept_confirmed")
			}
		}
		if relay && !accepted.Duplicate && s.mailbox != nil {
			forwarded, err := s.ForwardPending(ctx)
			result.Forwarded = forwarded
			result.ForwardErr = err
		}
		return result, nil
	}
}

func (s *Service) submitAnnounce(ctx context.Context, env protocol.Envelope, now time.Time) (SubmitResult, error) {
	announce, err := protocol.ParseAnnounce(env)
	if err != nil {
		_ = s.store.RejectUndecodable(env.From, "announce_invalid", now)
		return SubmitResult{}, fmt.Errorf("%w: %v", store.ErrJoinRejected, err)
	}
	// An announce under a since-renamed name (in flight during
	// the rename, or the client has not renamed locally yet)
	// resolves to the current roster row; its fingerprint is the
	// old-name fingerprint of the same keys (ADR-0011).
	canonical := s.canonical(env.From)
	member, ok, err := s.store.GetMember(canonical)
	if err != nil {
		return SubmitResult{}, err
	}
	announcedPub := member.PublicIdentity()
	announcedPub.Member = env.From
	announcedFP, fpErr := announcedPub.Fingerprint()
	if !ok || member.Revoked || fpErr != nil || announcedFP != announce.Fingerprint {
		// Announce with keys the roster does not hold: rotation or
		// a fresh join is the path, never a silent key swap.
		_ = s.store.RejectUndecodable(env.From, "announce_keys_not_on_roster", now)
		return SubmitResult{}, fmt.Errorf("%w: announce from %q does not match roster",
			store.ErrJoinRejected, env.From)
	}
	wire, err := protocol.Encode(env)
	if err != nil {
		return SubmitResult{}, err
	}
	accepted, err := s.store.AcceptEnvelope(env, wire, false, false, now)
	if err != nil {
		return SubmitResult{}, err
	}
	if !accepted.Duplicate {
		// Presence moves only on a genuinely new envelope: a
		// replayed announce a relay redelivers must not revive an
		// absent member, clear its absence alert, or trigger
		// dispatch. Redelivery below still re-offers unacked mail
		// on a duplicate, like the duplicate task.accept re-offer.
		if err := s.store.TouchAnnounce(canonical, announce.SkillVersion, announce.Capabilities, now); err != nil {
			return SubmitResult{}, err
		}
		_, _ = s.store.ClearAlerts("member_absent", canonical, now)
		if _, err := s.DispatchAvailable(ctx); err != nil {
			s.cfg.Logger.Warn("dispatch on announce", "member", canonical, "error", err)
		}
		// A re-announce may carry the skill update that unblocks
		// a deletion order (ADR-0013).
		if _, err := s.SendEvidenceDeletionOrders(ctx); err != nil {
			s.cfg.Logger.Warn("deletion orders on announce", "member", canonical, "error", err)
		}
	}
	result := SubmitResult{Duplicate: accepted.Duplicate}
	if s.mailbox != nil && env.From != s.cfg.Name {
		redelivered, err := s.Redeliver(ctx, canonical)
		result.Redelivered = redelivered
		result.ForwardErr = err
	}
	return result, nil
}

func (s *Service) submitHeartbeat(ctx context.Context, env protocol.Envelope, now time.Time) (SubmitResult, error) {
	payload, err := protocol.OpenHeartbeat(env, s.identity)
	if err != nil {
		_ = s.store.RejectUndecodable(env.From, "heartbeat_invalid", now)
		return SubmitResult{}, fmt.Errorf("%w: %v", store.ErrJoinRejected, err)
	}
	wire, err := protocol.Encode(env)
	if err != nil {
		return SubmitResult{}, err
	}
	accepted, err := s.store.AcceptEnvelope(env, wire, false, false, now)
	if err != nil {
		return SubmitResult{}, err
	}
	if accepted.Duplicate {
		// A replayed heartbeat is not a new beat: it must not
		// refresh last-heartbeat/last-seen, clear the absence
		// alert, ack mail, or trigger dispatch — otherwise a
		// relay replaying an old envelope revives an absent
		// member's presence. Exactly-once, like the generic
		// envelope path.
		return SubmitResult{Duplicate: true}, nil
	}
	canonical := s.canonical(env.From)
	if err := s.store.TouchHeartbeat(canonical, payload.SkillVersion, now); err != nil {
		return SubmitResult{}, err
	}
	if _, err := s.store.AckQueue(canonical, payload.AckedIDs, now); err != nil {
		return SubmitResult{}, err
	}
	_, _ = s.store.ClearAlerts("member_absent", canonical, now)
	if _, err := s.DispatchAvailable(ctx); err != nil {
		s.cfg.Logger.Warn("dispatch on heartbeat", "member", canonical, "error", err)
	}
	if _, err := s.SendEvidenceDeletionOrders(ctx); err != nil {
		s.cfg.Logger.Warn("deletion orders on heartbeat", "member", canonical, "error", err)
	}
	return SubmitResult{Duplicate: accepted.Duplicate}, nil
}

// isTaskLifecycleReply reports whether a type is a member's
// lifecycle reply to the maestro (accept/progress/result).
func isTaskLifecycleReply(typ protocol.MessageType) bool {
	switch typ {
	case protocol.MessageTaskAccept, protocol.MessageTaskProgress, protocol.MessageTaskResult:
		return true
	}
	return false
}

// inspectLocalPayload opens an envelope addressed to the maestro
// and applies the checks only a reader can: memory payloads must
// match the strict scoped-insight shape and task lifecycle
// payloads their strict shapes (a malformed one is not accepted and
// audited, never queued and never a transition) — except a
// result's contract fields (context_handle, verification entries,
// error code), which are parsed leniently here so the
// verification gate judges them inside the accept transaction
// and returns an invalid result (returned_unverified, member
// notified, return logged) instead of this pre-auth check
// rejecting it with no disposition or record (ADR-0008). A
// result/verdict's cited_insights are extracted for the reuse
// measurement, and a lifecycle reply's parsed content becomes
// the TaskEvent the store applies inside the accept transaction.
// A malformed citation list
// does not reject the result — Task 8 owns review schemas — but
// reports CitationInvalid so the store audits it inside the accept
// transaction (authenticated, non-duplicate only) and records no
// citation. This runs before authentication, so it must not write
// anything attributed to env.From itself.
func (s *Service) inspectLocalPayload(env protocol.Envelope, now time.Time) (store.AcceptOptions, error) {
	var opts store.AcceptOptions
	switch env.Type {
	case protocol.MessageMemoryAsk, protocol.MessageMemoryAnswer, protocol.MessageMemoryRefuse:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "memory_undecryptable", now)
			return opts, fmt.Errorf("%w: memory payload from %q does not open", memory.ErrInvalidPayload, env.From)
		}
		if err := memory.ValidatePayload(env.Type, env.Scope, payload, now); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_memory_payload", now)
			return opts, err
		}
	case protocol.MessageTaskAccept, protocol.MessageTaskProgress, protocol.MessageTaskResult:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "task_undecryptable", now)
			return opts, fmt.Errorf("%w: task payload from %q does not open", task.ErrInvalidPayload, env.From)
		}
		// A result's contract fields are gate-judged, not
		// parse-rejected here (see above); accept/progress keep
		// the strict shape, and a result malformed outside its
		// contract fields still does not accept via ParseResultForGate.
		if env.Type != protocol.MessageTaskResult {
			if err := task.ValidatePayload(env.Type, payload); err != nil {
				_ = s.store.RejectUndecodable(env.From, "invalid_task_payload", now)
				return opts, err
			}
		}
		event := store.TaskEvent{}
		switch env.Type {
		case protocol.MessageTaskAccept:
			accept, err := task.ParseAccept(payload)
			if err != nil {
				return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
			}
			event.Kind = "accept"
			event.Accepted = accept.Accepted
			event.Reason = accept.Reason
			event.DeclineCode = accept.DeclineCode
			event.PlanRevision = accept.PlanRevision
		case protocol.MessageTaskProgress:
			progress, err := task.ParseProgress(payload)
			if err != nil {
				return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
			}
			event.Kind = "progress"
			event.BlockerCode = progress.BlockerCode
			event.PlanRevision = progress.PlanRevision
		case protocol.MessageTaskResult:
			result, err := task.ParseResultForGate(payload)
			if err != nil {
				_ = s.store.RejectUndecodable(env.From, "invalid_task_payload", now)
				return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
			}
			event.Kind = "result"
			event.PlanRevision = result.PlanRevision
			// The verification gate judges the parsed result
			// inside the accept transaction (ADR-0008).
			event.Result = &result
			ids, _, err := memory.CitedInsights(payload)
			if err != nil {
				opts.CitationInvalid = true
			} else {
				opts.Citations = ids
			}
		}
		opts.TaskEvent = &event
	case protocol.MessageReviewVerdict:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "review_undecryptable", now)
			return opts, fmt.Errorf("%w: review payload from %q does not open", task.ErrInvalidPayload, env.From)
		}
		if err := task.ValidatePayload(env.Type, payload); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_review_payload", now)
			return opts, err
		}
		verdict, err := task.ParseReviewVerdict(payload)
		if err != nil {
			return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
		}
		ids, _, err := memory.CitedInsights(payload)
		if err != nil {
			opts.CitationInvalid = true
		} else {
			opts.Citations = ids
		}
		opts.TaskEvent = &store.TaskEvent{
			Kind: "verdict", Verdict: verdict.Verdict,
			ResultRef: verdict.ResultRef, Round: verdict.Round,
			FindingCodes: verdict.FindingCodes,
		}
	case protocol.MessageFileManifest, protocol.MessageFileChunk, protocol.MessageFileRequest:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "file_undecryptable", now)
			return opts, fmt.Errorf("%w: file payload from %q does not open", files.ErrInvalidPayload, env.From)
		}
		if err := files.ValidatePayload(env.Type, payload); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_file_payload", now)
			return opts, err
		}
		switch env.Type {
		case protocol.MessageFileManifest:
			m, err := files.ParseManifest(payload)
			if err != nil {
				return opts, err
			}
			opts.FileEvent = &store.FileEvent{Manifest: &m}
		case protocol.MessageFileChunk:
			c, err := files.ParseChunk(payload)
			if err != nil {
				return opts, err
			}
			opts.FileEvent = &store.FileEvent{Chunk: &c}
		}
	case protocol.MessageChatOpened, protocol.MessageChatUnavailable:
		// Chat replies carry strict shapes, and the payload task
		// binding must agree with the envelope task.
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "chat_undecryptable", now)
			return opts, fmt.Errorf("%w: chat payload from %q does not open", chat.ErrInvalidPayload, env.From)
		}
		if err := chat.ValidatePayload(env.Type, payload); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_chat_payload", now)
			return opts, err
		}
		if bound := chat.TaskIDOf(env.Type, payload); bound != env.TaskID {
			_ = s.store.RejectUndecodable(env.From, "chat_task_mismatch", now)
			return opts, fmt.Errorf("%w: %s envelope task %q != payload task %q",
				chat.ErrInvalidPayload, env.Type, env.TaskID, bound)
		}
	case protocol.MessageEffectPropose, protocol.MessageEffectConfirm:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "effect_undecryptable", now)
			return opts, fmt.Errorf("%w: effect payload from %q does not open", task.ErrInvalidPayload, env.From)
		}
		if err := task.ValidatePayload(env.Type, payload); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_effect_payload", now)
			return opts, err
		}
		event := store.EffectEvent{}
		if env.Type == protocol.MessageEffectPropose {
			proposal, err := task.ParseEffectProposal(payload)
			if err != nil {
				return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
			}
			event.Proposal = &proposal
		} else {
			confirmation, err := task.ParseEffectConfirmation(payload)
			if err != nil {
				return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
			}
			event.Confirmation = &confirmation
		}
		opts.EffectEvent = &event
	case protocol.MessageEvidenceDeleted:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "evidence_deleted_undecryptable", now)
			return opts, fmt.Errorf("%w: evidence.deleted payload from %q does not open", evidence.ErrInvalidPayload, env.From)
		}
		ack, err := evidence.ParseDeleted(payload)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_evidence_deleted_payload", now)
			return opts, err
		}
		if ack.TaskID != env.TaskID {
			_ = s.store.RejectUndecodable(env.From, "evidence_deleted_task_mismatch", now)
			return opts, fmt.Errorf("%w: evidence.deleted envelope task %q != payload task %q",
				evidence.ErrInvalidPayload, env.TaskID, ack.TaskID)
		}
		opts.EvidenceDeleted = &ack
	case protocol.MessageTeamBoardRequest:
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "team_board_request_undecryptable", now)
			return opts, fmt.Errorf("%w: team.board_request payload from %q does not open", teamboard.ErrInvalidPayload, env.From)
		}
		if err := teamboard.ValidatePayload(env.Type, payload); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_team_board_request_payload", now)
			return opts, err
		}
	case protocol.MessageEscalate:
		// Owner-gate maestro notes carry strict shapes and apply
		// in the accept transaction; other note to the maestro notices
		// stay free-form. A strict kind from the maestro, or
		// bound to a different task than the envelope, is
		// answered with a clear note.
		payload, err := env.OpenPayload(s.identity)
		if err != nil {
			_ = s.store.RejectUndecodable(env.From, "escalate_undecryptable", now)
			return opts, fmt.Errorf("%w: note to the maestro payload from %q does not open", task.ErrInvalidPayload, env.From)
		}
		if err := task.ValidatePayload(env.Type, payload); err != nil {
			_ = s.store.RejectUndecodable(env.From, "invalid_escalate_payload", now)
			return opts, err
		}
		kind := task.EscalateKind(payload)
		if task.IsOwnerEscalateKind(kind) {
			if env.From == s.cfg.Name {
				_ = s.store.RejectUndecodable(env.From, "owner_escalate_from_maestro", now)
				return opts, fmt.Errorf("%w: %s from the maestro; owner-gate maestro notes come from members", task.ErrInvalidPayload, kind)
			}
			esc, err := task.ParseEscalate(payload)
			if err != nil {
				return opts, fmt.Errorf("%w: %v", task.ErrInvalidPayload, err)
			}
			if env.TaskID != esc.TaskID {
				_ = s.store.RejectUndecodable(env.From, "owner_escalate_task_mismatch", now)
				return opts, fmt.Errorf("%w: %s envelope task %q != payload task %q",
					task.ErrInvalidPayload, kind, env.TaskID, esc.TaskID)
			}
			event := store.TaskEvent{
				Detail: esc.Detail, NarrowedScope: esc.NarrowedScope,
				Sensitivity: esc.Sensitivity, SensitiveActions: esc.SensitiveActions,
				OwnerAction: esc.Action, EscalateCode: esc.Code,
			}
			switch kind {
			case task.EscalateOwnerOverrideDirect:
				event.Kind = "owner_direct"
			case task.EscalateOwnerApproval:
				event.Kind = "owner_approval"
			case task.EscalateSensitivityRaise:
				event.Kind = "sensitivity_raise"
			}
			opts.TaskEvent = &event
		}
	}
	return opts, nil
}

// SendAsMaestro seals and routes a maestro-originated envelope.
// The payload is encrypted to the recipient; the mailbox relay and
// the audit log see metadata only.
//
// idempotencyKey is optional. Empty keeps the old behaviour: a
// random envelope ID that doubles as its own key, so every call is
// a new message. A caller-chosen key makes the send retry-safe,
// mirroring client send: the same key with the same recipient,
// type, task, scope, and payload returns the original envelope
// with duplicate=true and queues no second copy, while the same
// key with any of those changed is ErrIdempotencyConflict. The
// envelope ID is derived from key+content (see
// protocol.Identity.IdempotencyEnvelopeID) because a re-sealed
// retry never reproduces the original wire form, so the store's
// wire-hash dedup alone would call every retry a conflict. After
// queue retention deletes the acked original, a duplicate returns
// an envelope carrying only the identity/metadata fields.
func (s *Service) SendAsMaestro(ctx context.Context, to string, typ protocol.MessageType, taskID string, scope protocol.Scope, idempotencyKey string, payload []byte) (protocol.Envelope, bool, error) {
	// task.assign and review.request carry lifecycle records:
	// sending them generically would move work off-record, so
	// they go through AssignTask/DispatchReview only.
	if typ == protocol.MessageTaskAssign || typ == protocol.MessageReviewRequest ||
		typ == protocol.MessageOwnerOverride || typ == protocol.MessageEffectDecision ||
		typ == protocol.MessageEffectPropose || typ == protocol.MessageEffectConfirm {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: %s goes through the task/review/owner record (task-assign/review-open/owner-override), not generic send", typ)
	}
	if typ == protocol.MessageEscalate && task.IsOwnerEscalateKind(task.EscalateKind(payload)) {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: owner-gate maestro notes come from members, not generic maestro send")
	}
	if isFileType(typ) {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: %s goes through the artifact record (file-send), not generic send", typ)
	}
	if chat.IsChatType(typ) {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: %s goes through chat-open (maestro request) or comes from the member, not generic send", typ)
	}
	if teamboard.IsTeamBoardType(typ) {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: %s is the answer to a member's team.board_request, not generic send", typ)
	}
	if evidence.IsEvidenceType(typ) {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: %s goes through the recorded evidence lifecycle (retention/owner purge creates the order; the member acknowledges), not generic send", typ)
	}
	return s.sendAsMaestro(ctx, to, typ, taskID, scope, idempotencyKey, payload, false)
}

// sendAsMaestro is SendAsMaestro plus the recorded-lifecycle
// types, for the assignment/review paths that wrote the record
// first.
func (s *Service) sendAsMaestro(ctx context.Context, to string, typ protocol.MessageType, taskID string, scope protocol.Scope, idempotencyKey string, payload []byte, recorded bool) (protocol.Envelope, bool, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if typ == protocol.MessageMemberAnnounce || typ == protocol.MessageHeartbeat {
		return protocol.Envelope{}, false, fmt.Errorf("maestro: %s is a member-to-maestro message, not maestro-originated", typ)
	}
	_ = recorded
	if scope == "" {
		scope = protocol.ScopePairwise
	}
	if err := memory.ValidatePayload(typ, scope, payload, s.now()); err != nil {
		return protocol.Envelope{}, false, err
	}
	if err := task.ValidatePayload(typ, payload); err != nil {
		return protocol.Envelope{}, false, err
	}
	if err := files.ValidatePayload(typ, payload); err != nil {
		return protocol.Envelope{}, false, err
	}
	if err := chat.ValidatePayload(typ, payload); err != nil {
		return protocol.Envelope{}, false, err
	}
	if err := evidence.ValidatePayload(typ, payload); err != nil {
		return protocol.Envelope{}, false, err
	}
	if err := teamboard.ValidatePayload(typ, payload); err != nil {
		return protocol.Envelope{}, false, err
	}
	if typ == protocol.MessageTeamBoardRequest {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: team.board_request is a member request, never maestro-originated")
	}
	if typ == protocol.MessageEvidenceDeleted {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: evidence.deleted is a member acknowledgement, never maestro-originated")
	}
	if typ == protocol.MessageEvidenceDelete && evidence.TaskIDOf(typ, payload) != taskID {
		return protocol.Envelope{}, false, fmt.Errorf(
			"%w: evidence.delete envelope task %q != payload task %q",
			evidence.ErrInvalidPayload, taskID, evidence.TaskIDOf(typ, payload))
	}
	if typ == protocol.MessageChatOpened || typ == protocol.MessageChatUnavailable {
		return protocol.Envelope{}, false, fmt.Errorf(
			"maestro: %s is a member reply, never maestro-originated", typ)
	}
	if typ == protocol.MessageChatOpen && chat.TaskIDOf(typ, payload) != taskID {
		return protocol.Envelope{}, false, fmt.Errorf(
			"%w: chat.open envelope task %q != payload task %q",
			chat.ErrInvalidPayload, taskID, chat.TaskIDOf(typ, payload))
	}
	// Addressing a reserved old name routes to the renamed
	// member under its current name (ADR-0011); new mail is
	// sealed to the current name, never the alias.
	to = s.canonical(to)
	recipient, ok, err := s.store.GetMember(to)
	if err != nil {
		return protocol.Envelope{}, false, err
	}
	if !ok {
		return protocol.Envelope{}, false, fmt.Errorf("%w: %s", protocol.ErrUnknownMember, to)
	}
	var id string
	if idempotencyKey != "" {
		id = s.identity.IdempotencyEnvelopeID(to, typ, taskID, scope, idempotencyKey, payload)
		env, duplicate, err := s.duplicateSend(ctx, id, to, typ, taskID, scope, idempotencyKey)
		if err != nil || duplicate {
			return env, duplicate, err
		}
	} else {
		raw := make([]byte, 16)
		if _, err := rand.Read(raw); err != nil {
			return protocol.Envelope{}, false, err
		}
		id = "m-" + hex.EncodeToString(raw)
		idempotencyKey = id
	}
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: idempotencyKey, From: s.cfg.Name, To: to,
		Type: typ, TaskID: taskID, Scope: scope,
		Payload: payload, SentAt: s.now(),
	})
	if err != nil {
		return protocol.Envelope{}, false, err
	}
	if err := env.Seal(s.identity, recipient.PublicIdentity()); err != nil {
		return protocol.Envelope{}, false, err
	}
	result, err := s.Submit(ctx, env)
	if err != nil {
		// A concurrent send of the same key+content from another
		// process (CLI beside serve) can win between the dedup
		// lookup and Submit; its wire form differs from ours, so
		// the store reports a conflict. If the recorded envelope
		// ID is the derived one, this call was a duplicate retry,
		// not key reuse with different content.
		if errors.Is(err, protocol.ErrIdempotencyConflict) {
			if dupEnv, duplicate, dupErr := s.duplicateSend(ctx, id, to, typ, taskID, scope, idempotencyKey); duplicate {
				return dupEnv, true, dupErr
			}
		}
		return protocol.Envelope{}, false, err
	}
	if result.ForwardErr != nil {
		s.cfg.Logger.Warn("maestro mail queued, relay pending",
			"id", id, "to", to, "error", result.ForwardErr)
	}
	return env, result.Duplicate, nil
}

// duplicateSend resolves a caller-keyed send against the dedup
// record before anything is sealed or queued. duplicate=false with
// no error means the key is unused and the caller should send.
// A recorded ID other than the derived one means the key was first
// used with different content: conflict, nothing queued. A match
// is a retry: it is audited as message.duplicate, a still-queued
// original gets another forwarding attempt (the retry may be the
// first call with a working relay), and a terminally failed
// original is reported as an error instead of a quiet duplicate,
// mirroring client send.
func (s *Service) duplicateSend(ctx context.Context, id, to string, typ protocol.MessageType, taskID string, scope protocol.Scope, idempotencyKey string) (protocol.Envelope, bool, error) {
	record, found, err := s.store.LookupDedup(s.cfg.Name, idempotencyKey)
	if err != nil {
		return protocol.Envelope{}, false, err
	}
	if !found {
		return protocol.Envelope{}, false, nil
	}
	env := protocol.Envelope{
		Version: protocol.ProtocolVersion, ID: id,
		IdempotencyKey: idempotencyKey, From: s.cfg.Name, To: to,
		Type: typ, TaskID: taskID, Scope: scope, Encrypted: true,
	}
	if record.EnvelopeID != id {
		if err := s.store.RecordIdempotencyConflict(env, s.now()); err != nil {
			return protocol.Envelope{}, false, err
		}
		return protocol.Envelope{}, false, fmt.Errorf("%w: key %q already used for envelope %s with different content",
			protocol.ErrIdempotencyConflict, idempotencyKey, record.EnvelopeID)
	}
	if record.Item != nil {
		env = record.Item.Envelope
	}
	if err := s.store.RecordDuplicate(env, s.now()); err != nil {
		return protocol.Envelope{}, false, err
	}
	if record.Item != nil && record.Item.Status == store.QueueFailed {
		return env, true, fmt.Errorf("maestro: envelope %s already failed permanently (see queue): %s",
			env.ID, record.Item.LastError)
	}
	if record.Item != nil && record.Item.Status == store.QueueQueued && s.mailbox != nil {
		if _, err := s.ForwardPending(ctx); err != nil {
			s.cfg.Logger.Warn("maestro mail queued, relay pending",
				"id", id, "to", to, "error", err)
		}
	}
	return env, true, nil
}

// mailboxID derives the relay message ID for a forwarded envelope:
// a hash of hop, sender, and envelope ID. Envelope IDs keep the
// wider protocol shape (task:1, or 128 bytes long), which cannot
// appear verbatim in a mailbox message ID (128 bytes of
// [A-Za-z0-9._-]) — embedding one raw made a valid envelope poison
// the whole forwarding queue. The hash always fits, is stable
// across redelivery (so the Worker dedups the re-offer), and
// namespaces by sender and hop: two members using the same envelope
// ID do not collide, and the forwarded copy does not collide with
// the member's inbound copy already sitting in the relay. The store
// already does not accept a second envelope with the same (sender, ID), so
// only a SHA-256 collision could alias two forwarded envelopes.
func mailboxID(env protocol.Envelope) string {
	h := sha256.New()
	h.Write([]byte("muse-maestro-bridge/mailbox-forward/v1\n"))
	for _, field := range []string{env.From, env.ID} {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(field)))
		h.Write(lenBuf[:])
		h.Write([]byte(field))
	}
	return "maestro." + hex.EncodeToString(h.Sum(nil))
}

// forwardOne relays one queued item, reporting whether it was
// actually relayed. Permanent failures (oversize, ID conflict,
// invalid mailbox shape) move the item to the terminal failed
// state, raise an alert that stays open, and report not-relayed
// with no error, so later mail in the same pass still flows and no
// later pass retries or re-audits it. Transient failures return an
// error and leave the item queued for the next pass without audit
// spam.
func (s *Service) forwardOne(ctx context.Context, item store.QueueItem) (bool, error) {
	now := s.now()
	// Relay to the current routing name: the envelope may have
	// been sealed to a since-renamed name, whose mailbox row now
	// carries the new name (ADR-0011). The wire is unchanged;
	// the renamed client opens it under its previous name.
	recipient := item.ToMember
	if recipient == "" {
		recipient = item.Envelope.To
	}
	_, err := s.mailbox.Send(ctx, mailboxID(item.Envelope),
		recipient, string(item.Wire))
	if err == nil {
		if err := s.store.MarkForwarded(item.Seq, now); err != nil {
			return false, err
		}
		return true, nil
	}
	if errors.Is(err, ErrMailboxTooLarge) || errors.Is(err, ErrMailboxConflict) ||
		errors.Is(err, ErrMailboxInvalidShape) {
		_ = s.store.MarkForwardFailed(item.Seq, err.Error(), now)
		s.raiseAlert(ctx, "forward_failed", recipient,
			fmt.Sprintf("envelope %s to %s cannot relay: %v", item.Envelope.ID, recipient, err))
		return false, nil
	}
	if errors.Is(err, ErrMailboxAuth) {
		s.raiseAlert(ctx, "mailbox_auth", "",
			"mailbox relay rejected the maestro token; forwarding is stopped until it is fixed")
	}
	return false, err
}

// ForwardPending relays queued mail to the mailbox, oldest first.
// It stops at the first transient failure (relay down/auth),
// continues past permanent failures (now terminally failed), and
// reports how many items were actually relayed.
func (s *Service) ForwardPending(ctx context.Context) (int, error) {
	if s.mailbox == nil {
		return 0, nil
	}
	items, err := s.store.Unforwarded(100)
	if err != nil {
		return 0, err
	}
	forwarded := 0
	for _, item := range items {
		relayed, err := s.forwardOne(ctx, item)
		if err != nil {
			return forwarded, err
		}
		if relayed {
			forwarded++
		}
	}
	return forwarded, nil
}

// Redeliver re-offers a member's unacknowledged deliverable mail
// through the mailbox (reconnect catch-up). The relay dedups
// identical messages, and the member dedups by idempotency key, so
// offering again is always safe. Local mail never relays and
// terminally failed mail is never re-offered.
func (s *Service) Redeliver(ctx context.Context, member string) (int, error) {
	if s.mailbox == nil {
		return 0, nil
	}
	items, err := s.store.RedeliverableFor(member, 100)
	if err != nil {
		return 0, err
	}
	redelivered := 0
	for _, item := range items {
		relayed, err := s.forwardOne(ctx, item)
		if err != nil {
			return redelivered, err
		}
		if relayed {
			redelivered++
		}
	}
	return redelivered, nil
}

// PollResult counts one mailbox poll pass.
type PollResult struct {
	Received   int
	Joined     int
	Routed     int
	Duplicates int
	Rejected   int
	Forwarded  int
}

func isRejection(err error) bool {
	for _, sentinel := range []error{
		protocol.ErrUnknownMember, protocol.ErrRevokedMember,
		protocol.ErrUnsigned, protocol.ErrBadSignature,
		protocol.ErrIdempotencyConflict, protocol.ErrInviteInvalid,
		protocol.ErrInviteExpired, protocol.ErrInviteUsed,
		protocol.ErrInviteRevoked, store.ErrJoinRejected, memory.ErrInvalidPayload, task.ErrInvalidPayload,
	} {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// PollMailbox pulls the maestro's mailbox inbox and routes each
// message. The transport sender must match the envelope sender
// (claimed_member is never trusted). Audited rejections are acked
// away so poison mail cannot block the queue; transient failures
// leave the message unacked for the next poll.
func (s *Service) PollMailbox(ctx context.Context) (PollResult, error) {
	var result PollResult
	if s.mailbox == nil {
		return result, nil
	}
	// The relay returns at most 100 unacked per pull; keep pulling
	// while a full page came back and every message was acked away.
	for page := 0; page < 20; page++ {
		messages, err := s.mailbox.Inbox(ctx)
		if err != nil {
			if errors.Is(err, ErrMailboxAuth) {
				s.raiseAlert(ctx, "mailbox_auth", "",
					"mailbox relay rejected the maestro token; polling is stopped until it is fixed")
			}
			return result, err
		}
		if err := s.pollPage(ctx, messages, &result); err != nil {
			return result, err
		}
		if len(messages) < 100 {
			break
		}
	}
	return result, nil
}

func (s *Service) pollPage(ctx context.Context, messages []MailboxMessage, result *PollResult) error {
	for _, msg := range messages {
		result.Received++
		env, err := protocol.Decode([]byte(msg.Body))
		if err != nil {
			_ = s.store.RejectUndecodable(msg.Sender, "undecodable_envelope", s.now())
			result.Rejected++
			if err := s.mailbox.Ack(ctx, msg.ID); err != nil {
				return err
			}
			continue
		}
		// The transport sender must be the envelope sender, or
		// its rename counterpart while a rename lands across
		// maestro, mailbox, and client in any order (ADR-0011).
		if msg.Sender != env.From && !s.store.NamesSameMember(msg.Sender, env.From) {
			_ = s.store.RejectUndecodable(msg.Sender, "sender_mismatch", s.now())
			result.Rejected++
			if err := s.mailbox.Ack(ctx, msg.ID); err != nil {
				return err
			}
			continue
		}
		joined := env.Type == protocol.MessageMemberAnnounce && env.Encrypted
		submitted, err := s.Submit(ctx, env)
		if err != nil {
			if !isRejection(err) {
				return err
			}
			result.Rejected++
		} else {
			switch {
			case joined:
				result.Joined++
			case submitted.Duplicate:
				result.Duplicates++
			default:
				result.Routed++
			}
			result.Forwarded += submitted.Forwarded
		}
		if err := s.mailbox.Ack(ctx, msg.ID); err != nil {
			return err
		}
	}
	return nil
}

// raiseAlert persists an alert and notifies the sink when newly
// raised. Sink failures are logged; the persisted alert remains.
func (s *Service) raiseAlert(ctx context.Context, kind, member, detail string) {
	alert, raised, err := s.store.RaiseAlert(kind, member, detail, s.now(), s.cfg.RenotifyInterval)
	if err != nil {
		s.cfg.Logger.Error("raise alert", "kind", kind, "member", member, "error", err)
		return
	}
	if !raised {
		return
	}
	s.cfg.Logger.Warn("alert raised", "kind", kind, "member", member, "detail", detail)
	if s.sink != nil {
		if err := s.sink.Notify(ctx, alert); err != nil {
			s.cfg.Logger.Error("alert sink", "kind", kind, "error", err)
		}
	}
}

// CheckAlerts evaluates member absence, queue depth, audit
// anchor cadence, and overdue release-update tasks (ADR-0017),
// raising persisted alerts (and notifying the sink) for new
// conditions and clearing resolved ones. Returns the newly
// raised alerts.
func (s *Service) CheckAlerts(ctx context.Context) ([]store.Alert, error) {
	now := s.now()
	if _, err := s.CheckStuck(ctx); err != nil {
		s.cfg.Logger.Warn("check stuck tasks", "error", err)
	}
	var raised []store.Alert
	raise := func(kind, member, detail string) {
		alert, isNew, err := s.store.RaiseAlert(kind, member, detail, now, s.cfg.RenotifyInterval)
		if err != nil {
			s.cfg.Logger.Error("raise alert", "kind", kind, "error", err)
			return
		}
		if isNew {
			raised = append(raised, alert)
			if s.sink != nil {
				if err := s.sink.Notify(ctx, alert); err != nil {
					s.cfg.Logger.Error("alert sink", "kind", kind, "error", err)
				}
			}
		}
	}
	s.checkReleaseUpdates(raise)
	members, err := s.store.ListMembers()
	if err != nil {
		return raised, err
	}
	depths, _, err := s.store.QueueDepths()
	if err != nil {
		return raised, err
	}
	for _, member := range members {
		if member.Revoked || member.Name == s.cfg.Name {
			continue
		}
		lastSeen := member.JoinedAt
		if member.LastSeenAt != nil {
			lastSeen = *member.LastSeenAt
		}
		// Absence alerting follows presence: it never fires while
		// the member is present (dispatch-eligible), so the
		// effective threshold is the later of the configured
		// absence threshold and the present window. The detail
		// names the presence state (stale/absent).
		absenceAfter := s.cfg.AbsenceThreshold
		if s.cfg.TaskAvailableSeenWithin > absenceAfter {
			absenceAfter = s.cfg.TaskAvailableSeenWithin
		}
		if now.Sub(lastSeen) > absenceAfter {
			state := presenceStateAt(member, now,
				s.cfg.TaskAvailableSeenWithin, s.cfg.PresenceStaleWithin)
			raise("member_absent", member.Name, fmt.Sprintf(
				"member %s is %s, unseen since %s (%d unacked queued)",
				member.Name, state, lastSeen.Format(time.RFC3339), depths[member.Name]))
		} else {
			_, _ = s.store.ClearAlerts("member_absent", member.Name, now)
		}
		if !protocol.SkillAllowsSensitive(member.SkillVersion) {
			raise("stale_skill", member.Name, fmt.Sprintf(
				"member %s announced skill %q; sensitive work needs %s (signed update required)",
				member.Name, member.SkillVersion, protocol.MinSensitiveSkillVersion))
		} else {
			_, _ = s.store.ClearAlerts("stale_skill", member.Name, now)
		}
		if depths[member.Name] > s.cfg.QueueDepthThreshold {
			raise("queue_depth", member.Name, fmt.Sprintf(
				"member %s has %d unacked queued (threshold %d)",
				member.Name, depths[member.Name], s.cfg.QueueDepthThreshold))
		} else {
			_, _ = s.store.ClearAlerts("queue_depth", member.Name, now)
		}
	}
	head, err := s.store.AuditHead()
	if err != nil {
		return raised, err
	}
	if head.Seq > 0 {
		_, exportedAt, exported, err := s.store.LastAnchorExport()
		if err != nil {
			return raised, err
		}
		if !exported || now.Sub(exportedAt) > s.cfg.AnchorInterval {
			raw, _ := json.Marshal(head)
			raise("anchor_due", "", fmt.Sprintf(
				"audit anchor due: copy this head outside the maestro (owner chat): %s", raw))
		} else {
			_, _ = s.store.ClearAlerts("anchor_due", "", now)
		}
	}
	return raised, nil
}

// AnchorNow returns the current audit head and records its export.
// The caller surfaces it outside the maestro (owner chat).
func (s *Service) AnchorNow(actor string) (store.Anchor, error) {
	head, err := s.store.AuditHead()
	if err != nil {
		return store.Anchor{}, err
	}
	if err := s.store.RecordAnchorExport(head, actor, s.now()); err != nil {
		return store.Anchor{}, err
	}
	_, _ = s.store.ClearAlerts("anchor_due", "", s.now())
	return head, nil
}

// BackupNow takes a backup into the configured directory and prunes
// older backups beyond the keep count. Failures raise an alert.
func (s *Service) BackupNow() (store.BackupManifest, error) {
	if s.cfg.BackupDir == "" {
		return store.BackupManifest{}, errors.New("maestro: backup directory not configured")
	}
	now := s.now()
	dest := filepath.Join(s.cfg.BackupDir,
		"maestro-"+now.Format("20060102-150405")+".db")
	for i := 2; ; i++ {
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			break
		}
		dest = filepath.Join(s.cfg.BackupDir,
			fmt.Sprintf("maestro-%s-%d.db", now.Format("20060102-150405"), i))
	}
	manifest, err := s.store.Backup(dest, now)
	if err != nil {
		s.raiseAlert(context.Background(), "backup_failed", "",
			fmt.Sprintf("scheduled backup failed: %v", err))
		return store.BackupManifest{}, err
	}
	if err := s.pruneBackups(); err != nil {
		s.cfg.Logger.Warn("prune backups", "error", err)
	}
	return manifest, nil
}

func (s *Service) pruneBackups() error {
	entries, err := os.ReadDir(s.cfg.BackupDir)
	if err != nil {
		return err
	}
	var backups []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "maestro-") && strings.HasSuffix(entry.Name(), ".db") {
			backups = append(backups, entry.Name())
		}
	}
	sort.Strings(backups)
	for len(backups) > s.cfg.BackupKeep {
		oldest := backups[0]
		backups = backups[1:]
		if err := os.Remove(filepath.Join(s.cfg.BackupDir, oldest)); err != nil {
			return err
		}
		_ = os.Remove(filepath.Join(s.cfg.BackupDir, oldest+".manifest.json"))
		if _, err := s.store.AppendAudit("maestro", "backup.pruned", oldest, nil, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// Run is the service loop: wake on relay push (ADR-0014) to poll
// and forward, check alerts, take scheduled backups, apply
// retention. While push is connected the mailbox poll is only a
// rare fallback (PushFallbackInterval); against a legacy relay
// without /ws the configured PollInterval still applies. It runs
// until ctx is cancelled; transient relay failures are logged and
// retried, never fatal — queued mail waits durably.
func (s *Service) Run(ctx context.Context) error {
	s.cfg.Logger.Info("maestro service starting", "member", s.cfg.Name,
		"mailbox", s.mailbox != nil)
	// A scheduled operational retention policy is standing owner
	// approval to delete (ADR-0012); record it in the audit log
	// at startup so it is never a silent operator flag.
	// Evidence retention is finite by default (ADR-0013): its
	// effective policy is always audited at startup, default or
	// owner-set, so automatic evidence deletion is never silent.
	if policy, ownerSet, err := s.store.EvidencePolicy(); err == nil {
		if _, err := s.store.AppendAudit("maestro", "evidence.policy_active", "evidence_policy",
			map[string]any{
				"retention_days": policy.RetentionDays, "warning_days": policy.WarningDays,
				"participant_access_days": policy.ParticipantAccessDays,
				"owner_set":               ownerSet,
			}, s.now()); err != nil {
			s.cfg.Logger.Warn("audit evidence policy", "error", err)
		}
	} else {
		s.cfg.Logger.Warn("read evidence policy", "error", err)
	}
	if !s.cfg.Retention.IsZero() {
		if _, err := s.store.AppendAudit("maestro", "retention.policy_active", "store",
			map[string]any{
				"acked_queue_seconds": int64(s.cfg.Retention.AckedQueue / time.Second),
				"dedup_seconds":       int64(s.cfg.Retention.Dedup / time.Second),
				"invites_seconds":     int64(s.cfg.Retention.Invites / time.Second),
				"audit_seconds":       int64(s.cfg.Retention.Audit / time.Second),
				"traces_seconds":      int64(s.cfg.Retention.Traces / time.Second),
			}, s.now()); err != nil {
			s.cfg.Logger.Warn("audit retention policy", "error", err)
		}
	}
	// Push subscription (ADR-0014): wake on mail/reconnect
	// instead of polling every few seconds.
	wake := make(chan PushEvent, 1)
	var pushConnected atomic.Bool
	if s.mailbox != nil {
		go s.mailbox.Watch(ctx, func(ev PushEvent) {
			select {
			case wake <- ev:
			default: // a wake-up is already queued; one cycle drains all
			}
		}, func(connected bool) { pushConnected.Store(connected) })
	}
	pollInterval := func() time.Duration {
		if pushConnected.Load() && s.cfg.PollInterval < PushFallbackInterval {
			return PushFallbackInterval
		}
		return s.cfg.PollInterval
	}
	poll := time.NewTimer(pollInterval())
	defer poll.Stop()
	alerts := time.NewTicker(s.cfg.AlertInterval)
	defer alerts.Stop()
	var backupC, retentionC <-chan time.Time
	if s.cfg.BackupInterval > 0 && s.cfg.BackupDir != "" {
		ticker := time.NewTicker(s.cfg.BackupInterval)
		defer ticker.Stop()
		backupC = ticker.C
	}
	if s.cfg.RetentionInterval > 0 {
		ticker := time.NewTicker(s.cfg.RetentionInterval)
		defer ticker.Stop()
		retentionC = ticker.C
	}
	cycle := func() {
		if _, err := s.PollMailbox(ctx); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("mailbox poll", "error", err)
		}
		if _, err := s.ForwardPending(ctx); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("forward pending", "error", err)
		}
		// Advance long projects from durable state: a step
		// accepted while the maestro was down (or whose
		// activation failed) releases its dependents here.
		if _, err := s.ReconcileProjects(ctx); err != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("project reconcile", "error", err)
		}
	}
	// Resume after restart before the first cycle: re-offer
	// stranded assigns/reviews, activate what acceptance freed.
	s.projectResumeOnStart(ctx)
	// Evidence retention on startup: warn what entered its
	// warning window while the maestro was down, purge what is
	// due, dispatch deletion orders.
	if _, _, err := s.RunEvidenceRetention(ctx); err != nil && ctx.Err() == nil {
		s.cfg.Logger.Warn("evidence retention", "error", err)
	}
	cycle()
	if _, err := s.CheckAlerts(ctx); err != nil {
		s.cfg.Logger.Warn("check alerts", "error", err)
	}
	for {
		select {
		case <-ctx.Done():
			s.cfg.Logger.Info("maestro service stopping")
			return nil
		case <-wake:
			cycle()
			if !poll.Stop() {
				select {
				case <-poll.C:
				default:
				}
			}
			poll.Reset(pollInterval())
		case <-poll.C:
			cycle()
			poll.Reset(pollInterval())
		case <-alerts.C:
			if _, err := s.CheckAlerts(ctx); err != nil {
				s.cfg.Logger.Warn("check alerts", "error", err)
			}
		case <-backupC:
			if _, err := s.BackupNow(); err != nil {
				s.cfg.Logger.Warn("scheduled backup", "error", err)
			}
		case <-retentionC:
			if _, err := s.store.ApplyRetention(s.cfg.Retention, "maestro", s.now()); err != nil {
				s.cfg.Logger.Warn("retention", "error", err)
			}
			if _, _, err := s.RunEvidenceRetention(ctx); err != nil && ctx.Err() == nil {
				s.cfg.Logger.Warn("evidence retention", "error", err)
			}
		}
	}
}
