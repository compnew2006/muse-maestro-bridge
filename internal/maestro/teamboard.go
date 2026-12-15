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
// Asking is coalesced both ends: team_status does not re-ask
// while its newest board is seconds old, and the maestro answers
// one member at most once per teamBoardAnswerInterval (a repeat
// ask inside the interval gets a visible note, not a second full
// board build).

// teamBoardAnswerInterval is the maestro-side coalescing window:
// one full board answer per member per interval. A duplicate of
// the same request envelope still re-offers the original answer
// (dedup is checked first); a new request inside the window gets
// a team_board_rate_limited note saying when to ask again.
const teamBoardAnswerInterval = 30 * time.Second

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

// boardTaskRow renders one task as a board row. Sensitive work is
// a plain marker: teammates see the member is busy and since
// when, never what it is (the task id is withheld too — ids can
// be descriptive). A non-sensitive task whose record does not fit
// the board shape (an id with spaces, which task creation allows)
// degrades to a withheld marker instead of poisoning every board.
// Reviewing marks a review seat still owed a verdict.
func boardTaskRow(t store.Task, reviewing bool, startedAt *time.Time) teamboard.CurrentTask {
	row := teamboard.CurrentTask{
		State:     string(t.State),
		StartedAt: startedAt,
		Reviewing: reviewing,
	}
	switch {
	case t.Sensitivity == task.SensitivitySensitive:
		row.Sensitive = true
	case !teamboard.TaskRowFits(t.ID, t.Title):
		row.Withheld = true
	default:
		row.TaskID = t.ID
		row.Title = t.Title
	}
	return row
}

// BuildTeamBoard builds the board at now from the store: the
// confirmed, non-revoked roster (pending and revoked members are
// not on the team yet/anymore, so they do not appear), each with
// role, presence under cfg's thresholds, and current tasks —
// executor work plus review seats still owed a verdict, so a
// seated reviewer never looks free. The maestro row is present:
// the board is generated maestro-side at GeneratedAt, and the
// maestro has no last-seen signal of its own to be absent by. It
// needs only the store, so the `maestro team` CLI can print the
// same board members receive without the maestro identity.
//
// Rows past the caps, and rows trimmed to fit the sealed-envelope
// byte budget, are counted (OmittedMembers/OmittedTasks), never
// dropped silently.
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
	byID := make(map[string]store.Task, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
		if t.Assignee == "" || !currentTaskState(t.State) {
			continue
		}
		current[t.Assignee] = append(current[t.Assignee],
			boardTaskRow(t, false, taskStartedAt(t)))
	}
	// Review seats still owed a verdict occupy their reviewer
	// exactly as executor work occupies its assignee.
	seats, err := st.OpenReviewSeats()
	if err != nil {
		return teamboard.Board{}, err
	}
	for _, seat := range seats {
		t, ok := byID[seat.TaskID]
		if !ok || !currentTaskState(t.State) {
			continue
		}
		requested := seat.RequestedAt.UTC()
		current[seat.Reviewer] = append(current[seat.Reviewer],
			boardTaskRow(t, true, &requested))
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
			if a.Reviewing != b.Reviewing {
				return !a.Reviewing
			}
			return a.State < b.State
		})
		omittedTasks := 0
		if len(memberTasks) > teamboard.MaxTasksPerMember {
			omittedTasks = len(memberTasks) - teamboard.MaxTasksPerMember
			memberTasks = memberTasks[:teamboard.MaxTasksPerMember]
		}
		presence := string(row.State)
		if member.CurrentRole == protocol.RoleMaestro {
			// The maestro generated this board just now; it is
			// present by construction, whatever its (absent)
			// last-seen signal says.
			presence = teamboard.PresencePresent
		}
		board.Members = append(board.Members, teamboard.Member{
			Name:         member.Name,
			Role:         member.CurrentRole,
			Presence:     presence,
			CurrentTasks: memberTasks,
			OmittedTasks: omittedTasks,
		})
	}
	sort.Slice(board.Members, func(i, j int) bool {
		return board.Members[i].Name < board.Members[j].Name
	})
	if len(board.Members) > teamboard.MaxMembers {
		board.OmittedMembers = len(board.Members) - teamboard.MaxMembers
		board.Members = board.Members[:teamboard.MaxMembers]
	}
	if err := trimBoardToBudget(&board); err != nil {
		return teamboard.Board{}, err
	}
	if err := board.Validate(); err != nil {
		return teamboard.Board{}, err
	}
	return board, nil
}

// trimBoardToBudget shrinks a board until it fits one sealed
// envelope (teamboard.MaxBoardBytes), counting every row it
// removes. Task rows go first, from the member showing the most,
// so the roster itself survives longest; member rows go last.
// Only a pathological board (titles/ids that JSON-escape
// sixfold) ever reaches this — the row caps already fit ordinary
// boards — but the fit is guaranteed, not estimated.
func trimBoardToBudget(board *teamboard.Board) error {
	for {
		size, err := board.EncodedLen()
		if err != nil {
			return err
		}
		if size <= teamboard.MaxBoardBytes {
			return nil
		}
		totalTasks := 0
		for i := range board.Members {
			totalTasks += len(board.Members[i].CurrentTasks)
		}
		if totalTasks == 0 {
			if len(board.Members) == 0 {
				return fmt.Errorf("maestro: empty team board exceeds %d bytes", teamboard.MaxBoardBytes)
			}
			board.Members = board.Members[:len(board.Members)-1]
			board.OmittedMembers++
			continue
		}
		// Drop a batch sized to the excess (average task row
		// bytes, plus one) instead of re-measuring per row;
		// widest rows first so the roster survives longest. The
		// loop re-measures and repeats if the estimate was short.
		excess := size - teamboard.MaxBoardBytes
		drop := excess/(size/totalTasks) + 1
		for drop > 0 {
			widest := -1
			for i := range board.Members {
				if len(board.Members[i].CurrentTasks) > 0 &&
					(widest < 0 || len(board.Members[i].CurrentTasks) > len(board.Members[widest].CurrentTasks)) {
					widest = i
				}
			}
			if widest < 0 {
				break
			}
			member := &board.Members[widest]
			member.CurrentTasks = member.CurrentTasks[:len(member.CurrentTasks)-1]
			member.OmittedTasks++
			drop--
		}
	}
}

// TeamBoard is BuildTeamBoard at the service clock and thresholds.
func (s *Service) TeamBoard() (teamboard.Board, error) {
	return BuildTeamBoard(s.store, s.cfg, s.now())
}

// teamBoardAnswerKey scopes an answer (or refusal/failure note)
// to the canonical requester as well as the request envelope id:
// two members may reuse the same envelope id, and neither may
// swallow the other's board.
func teamBoardAnswerKey(requester, envelopeID string) string {
	return "team-board:" + requester + ":" + envelopeID
}

func teamBoardNoticeKey(requester, envelopeID, kind string) string {
	return "team-board-notice:" + requester + ":" + envelopeID + ":" + kind
}

// failTeamBoard makes a board failure visible to the requester
// and the record, never just a log line: an audit row
// (team_board.failed, with the stage) and a clear note to the
// member saying no board was sent and to ask again.
func (s *Service) failTeamBoard(ctx context.Context, env protocol.Envelope, requester, stage string, err error) {
	s.cfg.Logger.Warn("team board "+stage, "member", env.From, "error", err)
	if _, auditErr := s.store.AppendAudit(requester, "team_board.failed",
		env.ID, map[string]any{"stage": stage, "error": err.Error()}, s.now()); auditErr != nil {
		s.cfg.Logger.Warn("audit team board failure", "error", auditErr)
	}
	s.notifyMember(ctx, env.From, "team_board_failed", "",
		"team board could not be sent ("+stage+" failed at the maestro); "+
			"no board rows were sent — ask again in a moment, and if it keeps "+
			"failing tell the owner so the maestro record can be checked",
		teamBoardNoticeKey(requester, env.ID, "team_board_failed"))
}

// handleTeamBoardRequest answers one accepted team.board_request:
// the board, sealed to the asking member only. Only confirmed,
// non-revoked members get a board; anyone else gets a clear note
// saying why, recorded like other declines, and no board rows.
// Every failure path is likewise visible (failTeamBoard): a board
// that cannot be built is a note and an audit row, never silence.
//
// The answer is idempotency-keyed by requester + request envelope
// id, so a duplicate request re-offers the same answer without
// queueing a second copy (the file.request pattern). Note the
// answer's content is the board at first answer time: a member
// who wants a fresher board sends a new request, which is one
// small envelope — coalesced to one answer per member per
// teamBoardAnswerInterval, with a visible note inside the window.
func (s *Service) handleTeamBoardRequest(ctx context.Context, env protocol.Envelope) {
	requester := s.canonical(env.From)
	member, ok, err := s.store.GetMember(requester)
	if err != nil {
		s.failTeamBoard(ctx, env, requester, "lookup", err)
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
			teamBoardNoticeKey(requester, env.ID, "team_board_refused"))
		return
	}
	// A duplicate request re-offers the original answer: the
	// board content (generated_at at least) would differ on a
	// rebuild, so check the dedup record before building rather
	// than letting the same key meet different content.
	answerKey := teamBoardAnswerKey(requester, env.ID)
	if _, found, err := s.store.LookupDedup(s.cfg.Name, answerKey); err != nil {
		s.failTeamBoard(ctx, env, requester, "dedup lookup", err)
		return
	} else if found {
		if s.mailbox != nil {
			if _, err := s.ForwardPending(ctx); err != nil {
				s.cfg.Logger.Warn("team board re-offer", "member", env.From, "error", err)
			}
		}
		return
	}
	// Coalescing: one full board per member per interval. The
	// member already holds a board seconds old; say so plainly
	// instead of rebuilding, and say when a fresh ask will be
	// answered.
	now := s.now()
	s.teamBoardMu.Lock()
	last, answered := s.teamBoardAnswered[requester]
	s.teamBoardMu.Unlock()
	if answered && now.Sub(last) < teamBoardAnswerInterval {
		retryAt := last.Add(teamBoardAnswerInterval)
		if _, auditErr := s.store.AppendAudit(requester, "team_board.rate_limited",
			env.ID, map[string]any{"retry_at": retryAt.Format(time.RFC3339)}, now); auditErr != nil {
			s.cfg.Logger.Warn("audit team board rate limit", "error", auditErr)
		}
		s.notifyMember(ctx, env.From, "team_board_rate_limited", "",
			fmt.Sprintf("team board not resent: you were sent one at %s; "+
				"the newest board you hold is current as of then — ask again after %s for a fresher one",
				last.Format(time.RFC3339), retryAt.Format(time.RFC3339)),
			teamBoardNoticeKey(requester, env.ID, "team_board_rate_limited"))
		return
	}
	board, err := s.TeamBoard()
	if err != nil {
		s.failTeamBoard(ctx, env, requester, "build", err)
		return
	}
	payload, err := teamboard.MarshalBoard(board)
	if err != nil {
		s.failTeamBoard(ctx, env, requester, "marshal", err)
		return
	}
	if _, _, err := s.sendAsMaestro(ctx, env.From, protocol.MessageTeamBoard,
		"", protocol.ScopePrivate, answerKey, payload, true); err != nil {
		s.failTeamBoard(ctx, env, requester, "answer", err)
		return
	}
	s.teamBoardMu.Lock()
	if s.teamBoardAnswered == nil {
		s.teamBoardAnswered = make(map[string]time.Time)
	}
	s.teamBoardAnswered[requester] = now
	s.teamBoardMu.Unlock()
}
