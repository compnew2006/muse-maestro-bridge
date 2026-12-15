package maestro

import (
	"context"
	"fmt"
	"sort"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
	"wakilmesh/internal/task"
	"wakilmesh/internal/teamboard"
)

// Team board (owner order 2026-12-15, ADR-0016): every confirmed
// member can see the team — names, roles, presence, and what task
// each member is currently working on (title, state, start time).
// The member asks with team.board_request; the maestro answers
// that member only, sealed, with team.board. Sensitive tasks
// appear as a plain sensitive marker (state and start time, no
// title and no task id), and results, evidence, briefs,
// classification reasons, sensitive actions, fingerprints, and
// keys never appear.
//
// There is no unsolicited board send. A push on every presence or
// task change would wake every member for every teammate's state
// move; instead the board is fresh at each request, and asking is
// one small envelope (`client team`, or the member team_status
// tool, which requests and shows the latest board received).

// currentTaskState reports whether a task state means a member is
// currently working on the task, for the team board. It is wider
// than the presence in-flight set: a task waiting on review, a
// tie-break, the owner, or an owner pause still occupies its
// member, so teammates should see the member as busy with it.
// Available/awaiting-assignment work has no member yet, and
// terminal states (accepted, rejected, cancelled,
// outcome_resolved) are finished work, which the board never
// shows.
func currentTaskState(state store.TaskState) bool {
	switch state {
	case store.TaskAssigned, store.TaskRunning, store.TaskRepair,
		store.TaskStuck, store.TaskOutcomeUnknown,
		store.TaskAwaitingReview, store.TaskAwaitingTieBreak,
		store.TaskEscalatedOwner, store.TaskAwaitingOwnerApproval,
		store.TaskPausedOwner:
		return true
	}
	return false
}

// taskStartedAt is when a member's work on a task started, for
// the board: when they accepted it, else when it was assigned to
// them, else when the task was created.
func taskStartedAt(t store.Task) *time.Time {
	for _, at := range []*time.Time{t.AcceptedAt, t.AssignedAt} {
		if at != nil {
			started := at.UTC()
			return &started
		}
	}
	created := t.CreatedAt.UTC()
	return &created
}

// BuildTeamBoard builds the board at now from the store: the
// confirmed, non-revoked roster (pending and revoked members are
// not on the team yet/anymore, so they do not appear), each with
// role, presence under cfg's thresholds, and current tasks. It
// needs only the store, so the `maestro team` CLI can print the
// same board members receive without the maestro identity.
func BuildTeamBoard(st *store.Store, cfg Config, now time.Time) (teamboard.Board, error) {
	cfg.defaults()
	now = now.UTC()
	rows, err := PresenceReport(st, cfg, now)
	if err != nil {
		return teamboard.Board{}, err
	}
	tasks, err := st.ListTasks("")
	if err != nil {
		return teamboard.Board{}, err
	}
	current := make(map[string][]teamboard.CurrentTask)
	for _, t := range tasks {
		if t.Assignee == "" || !currentTaskState(t.State) {
			continue
		}
		row := teamboard.CurrentTask{
			State:     string(t.State),
			StartedAt: taskStartedAt(t),
		}
		if t.Sensitivity == task.SensitivitySensitive {
			// Sensitive work: teammates see the member is busy
			// and since when, never what it is. The task id is
			// withheld too — ids can be descriptive.
			row.Sensitive = true
		} else {
			row.TaskID = t.ID
			row.Title = t.Title
		}
		current[t.Assignee] = append(current[t.Assignee], row)
	}
	board := teamboard.Board{GeneratedAt: now, Members: []teamboard.Member{}}
	for _, row := range rows {
		member := row.Member
		if !member.Confirmed || member.Revoked {
			continue
		}
		memberTasks := current[member.Name]
		// Oldest work first, then by id/title for a stable board
		// between two requests with nothing changed.
		sort.Slice(memberTasks, func(i, j int) bool {
			a, b := memberTasks[i], memberTasks[j]
			if a.StartedAt != nil && b.StartedAt != nil && !a.StartedAt.Equal(*b.StartedAt) {
				return a.StartedAt.Before(*b.StartedAt)
			}
			if a.TaskID != b.TaskID {
				return a.TaskID < b.TaskID
			}
			return a.State < b.State
		})
		if len(memberTasks) > teamboard.MaxTasksPerMember {
			memberTasks = memberTasks[:teamboard.MaxTasksPerMember]
		}
		board.Members = append(board.Members, teamboard.Member{
			Name:         member.Name,
			Role:         member.CurrentRole,
			Presence:     string(row.State),
			CurrentTasks: memberTasks,
		})
	}
	sort.Slice(board.Members, func(i, j int) bool {
		return board.Members[i].Name < board.Members[j].Name
	})
	if len(board.Members) > teamboard.MaxMembers {
		board.Members = board.Members[:teamboard.MaxMembers]
	}
	if err := board.Validate(); err != nil {
		return teamboard.Board{}, err
	}
	return board, nil
}

// TeamBoard is BuildTeamBoard at the service clock and thresholds.
func (s *Service) TeamBoard() (teamboard.Board, error) {
	return BuildTeamBoard(s.store, s.cfg, s.now())
}

// handleTeamBoardRequest answers one accepted team.board_request:
// the board, sealed to the asking member only. Only confirmed,
// non-revoked members get a board; anyone else gets a clear note
// saying why, recorded like other declines, and no board rows.
//
// The answer is idempotency-keyed by the request envelope id, so
// a duplicate request re-offers the same answer without queueing
// a second copy (the file.request pattern). Note the answer's
// content is the board at first answer time: a member who wants
// a fresher board sends a new request, which is one small
// envelope.
func (s *Service) handleTeamBoardRequest(ctx context.Context, env protocol.Envelope) {
	requester := s.canonical(env.From)
	member, ok, err := s.store.GetMember(requester)
	if err != nil {
		s.cfg.Logger.Warn("team board request lookup", "member", env.From, "error", err)
		return
	}
	if !ok || !member.Confirmed || member.Revoked {
		reason := "not a confirmed team member yet; the board opens after the owner confirms your fingerprint"
		if ok && member.Revoked {
			reason = "this identity was revoked, so the team board is closed to it"
		}
		if _, auditErr := s.store.AppendAudit(requester, "team_board.refused",
			env.ID, map[string]any{"reason": reason}, s.now()); auditErr != nil {
			s.cfg.Logger.Warn("audit team board decline", "error", auditErr)
		}
		s.notifyMember(ctx, env.From, "team_board_refused", "",
			fmt.Sprintf("team board not sent: %s", reason),
			"team-board-notice:"+env.ID+":team_board_refused")
		return
	}
	// A duplicate request re-offers the original answer: the
	// board content (generated_at at least) would differ on a
	// rebuild, so check the dedup record before building rather
	// than letting the same key meet different content.
	if _, found, err := s.store.LookupDedup(s.cfg.Name, "team-board:"+env.ID); err != nil {
		s.cfg.Logger.Warn("team board dedup lookup", "member", env.From, "error", err)
		return
	} else if found {
		if s.mailbox != nil {
			if _, err := s.ForwardPending(ctx); err != nil {
				s.cfg.Logger.Warn("team board re-offer", "member", env.From, "error", err)
			}
		}
		return
	}
	board, err := s.TeamBoard()
	if err != nil {
		s.cfg.Logger.Warn("team board build", "member", env.From, "error", err)
		return
	}
	payload, err := teamboard.MarshalBoard(board)
	if err != nil {
		s.cfg.Logger.Warn("team board marshal", "member", env.From, "error", err)
		return
	}
	if _, _, err := s.sendAsMaestro(ctx, env.From, protocol.MessageTeamBoard,
		"", protocol.ScopePrivate, "team-board:"+env.ID, payload, true); err != nil {
		s.cfg.Logger.Warn("team board answer", "member", env.From, "error", err)
	}
}
