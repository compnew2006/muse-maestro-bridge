package store

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Review loop (Task 8). The maestro store is the record: a round
// opens per submitted result with a quorum by sensitivity (normal
// one reviewer, large/sensitive two independent), verdicts apply
// inside the envelope accept transaction, and the outcome —
// accept, repair (max MaxRepairRounds, then owner note to the maestro),
// reject, or maestro tie-break on a split — is one audited
// transition. Independence is structural: requests are sealed to
// each reviewer alone naming no other reviewer, verdicts travel
// reviewer → maestro only, and nothing is sent to a reviewer about
// a round until every seat has recorded. No self-review: the
// executor and every past assignee are ineligible seats and their
// verdicts are not accepted on record, even after a role change.
const MaxRepairRounds = 2

// Review round states.
const (
	ReviewOpen           = "open"
	ReviewTieBreak       = "tie_break"
	ReviewAccepted       = "accepted"
	ReviewRepair         = "repair"
	ReviewRejected       = "rejected"
	ReviewEscalatedOwner = "escalated_owner"
)

// ReviewRound is one review of one submitted result.
type ReviewRound struct {
	ID               int64
	TaskID           string
	Round            int
	ResultEnvelopeID string
	Executor         string
	Sensitivity      task.Sensitivity
	Required         int
	State            string
	Decision         task.Verdict // tie-break / owner decision, "" otherwise
	DecidedBy        string
	CreatedAt        time.Time
	ClosedAt         *time.Time
}

// ReviewAssignment is one quorum seat: who was asked, and the
// verdict they recorded (metadata only; findings stay sealed in
// the verdict envelope).
type ReviewAssignment struct {
	RoundID           int64
	Reviewer          string
	RequestedAt       time.Time
	Verdict           task.Verdict
	VerdictEnvelopeID string
	VerdictAt         *time.Time
}

// ReviewDetail is a round with its seats.
type ReviewDetail struct {
	Round       ReviewRound
	Assignments []ReviewAssignment
}

const reviewRoundColumns = `id, task_id, round, result_envelope_id, executor,
	sensitivity, required, state, decision, decided_by, created_at, closed_at`

func scanReviewRound(row interface{ Scan(...any) error }) (ReviewRound, error) {
	var r ReviewRound
	var created int64
	var closed sql.NullInt64
	err := row.Scan(&r.ID, &r.TaskID, &r.Round, &r.ResultEnvelopeID, &r.Executor,
		&r.Sensitivity, &r.Required, &r.State, &r.Decision, &r.DecidedBy,
		&created, &closed)
	if err != nil {
		return ReviewRound{}, err
	}
	r.CreatedAt = fromNanos(created)
	r.ClosedAt = nullNanos(closed)
	return r, nil
}

func assignmentsTx(tx *sql.Tx, roundID int64) ([]ReviewAssignment, error) {
	rows, err := tx.Query(
		`SELECT round_id, reviewer, requested_at, verdict, verdict_envelope_id, verdict_at
		 FROM review_assignments WHERE round_id = ? ORDER BY reviewer`, roundID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewAssignment
	for rows.Next() {
		var a ReviewAssignment
		var requested int64
		var verdictAt sql.NullInt64
		if err := rows.Scan(&a.RoundID, &a.Reviewer, &requested, &a.Verdict,
			&a.VerdictEnvelopeID, &verdictAt); err != nil {
			return nil, err
		}
		a.RequestedAt = fromNanos(requested)
		a.VerdictAt = nullNanos(verdictAt)
		out = append(out, a)
	}
	return out, rows.Err()
}

func latestRoundTx(tx *sql.Tx, taskID string) (ReviewRound, bool, error) {
	r, err := scanReviewRound(tx.QueryRow(
		`SELECT `+reviewRoundColumns+` FROM review_rounds
		 WHERE task_id = ? ORDER BY round DESC LIMIT 1`, taskID))
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewRound{}, false, nil
	}
	if err != nil {
		return ReviewRound{}, false, err
	}
	return r, true, nil
}

// eligibleReviewerTx checks one seat: on the roster, unrevoked,
// current role reviewer, fingerprint-confirmed for sensitive work,
// and never the executor or a past assignee — a role change after
// executing grants no right to review that work.
func eligibleReviewerTx(tx *sql.Tx, t Task, name string) error {
	if name == t.Assignee || containsName(t.PastAssignees, name) {
		return fmt.Errorf("store: %q executed task %s and cannot review it (no self-review)", name, t.ID)
	}
	member, ok, err := getMemberTx(tx, name)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s", protocol.ErrUnknownMember, name)
	}
	if member.Revoked {
		return fmt.Errorf("%w: %s", protocol.ErrRevokedMember, name)
	}
	if member.CurrentRole != protocol.RoleReviewer {
		return fmt.Errorf("store: %q current role is %q, not reviewer", name, member.CurrentRole)
	}
	if t.Sensitivity == task.SensitivitySensitive && !member.Confirmed {
		return fmt.Errorf("store: sensitive review cannot go to unconfirmed member %q", name)
	}
	if t.Sensitivity == task.SensitivitySensitive && !protocol.SkillAllowsSensitive(member.SkillVersion) {
		return fmt.Errorf("%w: reviewer %q announced %q, sensitive review needs %s",
			ErrStaleSkill, name, member.SkillVersion, protocol.MinSensitiveSkillVersion)
	}
	if busyID, busy, err := occupyingTaskForTx(tx, name, t.ID); err != nil {
		return err
	} else if busy {
		return fmt.Errorf("store: reviewer %q is occupied by task %s", name, busyID)
	}
	return nil
}

// confirmedReviewerTx reports whether the named seat holder's
// fingerprint is owner-confirmed. A seat whose member record is
// gone counts as unconfirmed: sensitive work never rides on a
// fingerprint nobody confirmed.
func confirmedReviewerTx(tx *sql.Tx, name string) (bool, error) {
	member, ok, err := getMemberTx(tx, name)
	if err != nil {
		return false, err
	}
	return ok && member.Confirmed && protocol.SkillAllowsSensitive(member.SkillVersion), nil
}

// unconfirmedSeatsTx names the seats whose holder is not
// fingerprint-confirmed — ineligible the moment a round turns
// sensitive, however eligible they were when seated.
func unconfirmedSeatsTx(tx *sql.Tx, assignments []ReviewAssignment) ([]string, error) {
	var names []string
	for _, a := range assignments {
		confirmed, err := confirmedReviewerTx(tx, a.Reviewer)
		if err != nil {
			return nil, err
		}
		if !confirmed {
			names = append(names, a.Reviewer)
		}
	}
	return names, nil
}

// EligibleReviewers lists who may take a seat for the task's
// pending result right now, most recently seen first, then name.
func (s *Store) EligibleReviewers(taskID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	err := s.withTxLocked(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)
		}
		rows, err := tx.Query(`SELECT ` + memberColumns + ` FROM members ORDER BY name`)
		if err != nil {
			return err
		}
		var members []Member
		for rows.Next() {
			member, err := scanMember(rows)
			if err != nil {
				rows.Close()
				return err
			}
			members = append(members, member)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		type candidate struct {
			name     string
			lastSeen time.Time
		}
		var eligible []candidate
		for _, member := range members {
			if err := eligibleReviewerTx(tx, t, member.Name); err != nil {
				continue
			}
			seen := member.JoinedAt
			if member.LastSeenAt != nil {
				seen = *member.LastSeenAt
			}
			eligible = append(eligible, candidate{member.Name, seen})
		}
		sort.Slice(eligible, func(i, j int) bool {
			if !eligible[i].lastSeen.Equal(eligible[j].lastSeen) {
				return eligible[i].lastSeen.After(eligible[j].lastSeen)
			}
			return eligible[i].name < eligible[j].name
		})
		for _, c := range eligible {
			names = append(names, c.name)
		}
		return nil
	})
	return names, err
}

// OpenReview opens (or tops up) the review round for the task's
// pending result. The quorum is fixed by the task's recorded
// sensitivity — opening with fewer or more seats than required is
// not accepted, never a silent quorum drop. Re-opening an open round
// with its existing seats is an idempotent retry; after a
// sensitivity raise widened the quorum (inside the raise
// transaction), naming the additional reviewer tops the round up.
// A sensitive round holding an unrecorded unconfirmed seat does not accept
// dispatch/top-up until that seat is replaced. The maestro service
// sends the sealed requests; this record is what makes the seats
// durable first.
func (s *Store) OpenReview(taskID string, reviewers []string, actor string, now time.Time) (ReviewDetail, error) {
	if err := requireNow(now); err != nil {
		return ReviewDetail{}, err
	}
	if strings.TrimSpace(actor) == "" {
		return ReviewDetail{}, fmt.Errorf("store: review actor is required")
	}
	var detail ReviewDetail
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		if t.State != TaskAwaitingReview || t.ResultEnvelopeID == "" {
			return &rejection{fmt.Errorf("%w: task %s is %s, no result awaiting review",
				ErrTaskTransition, taskID, t.State)}
		}
		if t.OwnerApprovalState == task.OwnerApprovalPending {
			return &rejection{fmt.Errorf(
				"%w: task %s awaits owner approval %s; review waits for the gate",
				ErrOwnerGate, taskID, t.OwnerApprovalID)}
		}
		required := t.Sensitivity.RequiredReviewers()
		round, exists, err := latestRoundTx(tx, taskID)
		if err != nil {
			return err
		}
		if exists && round.ResultEnvelopeID == t.ResultEnvelopeID &&
			(round.State == ReviewOpen || round.State == ReviewTieBreak) {
			// Existing round for this result: top up seats if the
			// quorum widened (sensitivity raise), else idempotent.
			assignments, err := assignmentsTx(tx, round.ID)
			if err != nil {
				return err
			}
			seated := map[string]bool{}
			for _, a := range assignments {
				seated[a.Reviewer] = true
			}
			if round.Required != required || round.Sensitivity != t.Sensitivity {
				round.Required = required
				round.Sensitivity = t.Sensitivity
				if _, err := tx.Exec(
					`UPDATE review_rounds SET required = ?, sensitivity = ? WHERE id = ?`,
					required, t.Sensitivity, round.ID); err != nil {
					return err
				}
			}
			if t.Sensitivity == task.SensitivitySensitive {
				// A seat taken under a lower classification by an
				// unconfirmed reviewer does not become eligible by
				// the raise: decline dispatch/top-up until the seat
				// is replaced (review-replace-seat), so no sensitive
				// request is (re)sent to them. Recorded verdicts are
				// the raise transaction's to invalidate, not this
				// check's.
				for _, a := range assignments {
					if a.Verdict != "" {
						continue
					}
					confirmed, err := confirmedReviewerTx(tx, a.Reviewer)
					if err != nil {
						return err
					}
					if !confirmed {
						return &rejection{fmt.Errorf(
							"store: task %s sensitive review seat %q is not fingerprint-confirmed; replace the seat before dispatch",
							taskID, a.Reviewer)}
					}
				}
			}
			for _, name := range reviewers {
				if seated[name] {
					continue
				}
				if len(assignments) >= required {
					return &rejection{fmt.Errorf(
						"store: task %s review quorum is %d, seat for %q would exceed it",
						taskID, required, name)}
				}
				if err := eligibleReviewerTx(tx, t, name); err != nil {
					return &rejection{err}
				}
				if _, err := tx.Exec(
					`INSERT INTO review_assignments (round_id, reviewer, requested_at)
					 VALUES (?, ?, ?)`, round.ID, name, nanos(now)); err != nil {
					return err
				}
				seated[name] = true
				assignments = append(assignments, ReviewAssignment{
					RoundID: round.ID, Reviewer: name, RequestedAt: now.UTC()})
				if _, err := appendAuditTx(tx, actor, "review.seat_added", taskID,
					map[string]any{"round": round.Round, "reviewer": name,
						"required": required}, now); err != nil {
					return err
				}
			}
			if len(assignments) != required {
				return &rejection{fmt.Errorf(
					"store: task %s (%s) needs %d reviewers, %d seated",
					taskID, t.Sensitivity, required, len(assignments))}
			}
			detail = ReviewDetail{Round: round, Assignments: assignments}
			return nil
		}
		if len(reviewers) != required {
			return &rejection{fmt.Errorf(
				"store: task %s (%s) needs exactly %d reviewers, got %d",
				taskID, t.Sensitivity, required, len(reviewers))}
		}
		seen := map[string]bool{}
		for _, name := range reviewers {
			if seen[name] {
				return &rejection{fmt.Errorf("store: reviewer %q named twice for task %s", name, taskID)}
			}
			seen[name] = true
			if err := eligibleReviewerTx(tx, t, name); err != nil {
				return &rejection{err}
			}
		}
		nextRound := 1
		if exists {
			nextRound = round.Round + 1
		}
		res, err := tx.Exec(
			`INSERT INTO review_rounds
			 (task_id, round, result_envelope_id, executor, sensitivity, required, state, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			taskID, nextRound, t.ResultEnvelopeID, t.Assignee, t.Sensitivity,
			required, ReviewOpen, nanos(now))
		if err != nil {
			return err
		}
		roundID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		detail.Round = ReviewRound{
			ID: roundID, TaskID: taskID, Round: nextRound,
			ResultEnvelopeID: t.ResultEnvelopeID, Executor: t.Assignee,
			Sensitivity: t.Sensitivity, Required: required,
			State: ReviewOpen, CreatedAt: now.UTC(),
		}
		for _, name := range reviewers {
			if _, err := tx.Exec(
				`INSERT INTO review_assignments (round_id, reviewer, requested_at)
				 VALUES (?, ?, ?)`, roundID, name, nanos(now)); err != nil {
				return err
			}
			detail.Assignments = append(detail.Assignments, ReviewAssignment{
				RoundID: roundID, Reviewer: name, RequestedAt: now.UTC()})
		}
		_, err = appendAuditTx(tx, actor, "review.opened", taskID,
			map[string]any{"round": nextRound, "result_envelope_id": t.ResultEnvelopeID,
				"sensitivity": string(t.Sensitivity), "required": required,
				"reviewers": strings.Join(reviewers, ",")}, now)
		return err
	})
	return detail, err
}

// ReviewRounds returns every round for a task with its seats,
// oldest first — the review history behind task-show and the
// owner summary.
func (s *Store) ReviewRounds(taskID string) ([]ReviewDetail, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var details []ReviewDetail
	err := s.withTxLocked(func(tx *sql.Tx) error {
		rows, err := tx.Query(
			`SELECT `+reviewRoundColumns+` FROM review_rounds
			 WHERE task_id = ? ORDER BY round`, taskID)
		if err != nil {
			return err
		}
		var rounds []ReviewRound
		for rows.Next() {
			round, err := scanReviewRound(rows)
			if err != nil {
				rows.Close()
				return err
			}
			rounds = append(rounds, round)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, round := range rounds {
			assignments, err := assignmentsTx(tx, round.ID)
			if err != nil {
				return err
			}
			details = append(details, ReviewDetail{Round: round, Assignments: assignments})
		}
		return nil
	})
	return details, err
}

// OpenReviewSeat is one review seat still owed a verdict: the
// task, who holds the seat, and when they were asked.
type OpenReviewSeat struct {
	TaskID      string
	Reviewer    string
	RequestedAt time.Time
}

// OpenReviewSeats lists every seat with no verdict recorded in a
// task's latest round while that round is still open or in
// tie-break — the reviewers currently occupied by review work, for
// the team board (ADR-0016). A recorded verdict ends the seat's
// occupation even while the round waits on others or the maestro.
func (s *Store) OpenReviewSeats() ([]OpenReviewSeat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT r.task_id, a.reviewer, a.requested_at
		 FROM review_assignments a
		 JOIN review_rounds r ON r.id = a.round_id
		 WHERE r.state IN (?, ?) AND a.verdict = ''
		   AND r.round = (SELECT MAX(round) FROM review_rounds WHERE task_id = r.task_id)
		 ORDER BY a.reviewer, r.task_id`,
		ReviewOpen, ReviewTieBreak)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var seats []OpenReviewSeat
	for rows.Next() {
		var seat OpenReviewSeat
		var requested int64
		if err := rows.Scan(&seat.TaskID, &seat.Reviewer, &requested); err != nil {
			return nil, err
		}
		seat.RequestedAt = fromNanos(requested)
		seats = append(seats, seat)
	}
	return seats, rows.Err()
}

// RaiseSensitivity raises a task's classification to sensitive
// (ADR-0006: any member may raise, only the owner may lower —
// lowering is not implemented here and no caller may fake it).
// The recorded sensitivity is authoritative for the review quorum
// from this point, so an open round widens inside this same
// transaction — required and sensitivity move with the task, and
// no verdict can decide the round before the widened quorum is
// seated and recorded, even if no second seat can be found yet
// (the top-up that follows is dispatch, not the widening).
// Seats held by unconfirmed-fingerprint reviewers (eligible under
// normal/large, never under sensitive) are named in the audit:
// their unrecorded seat must be replaced before dispatch and
// their verdict is not accepted, and a verdict they already recorded
// under the lower classification is invalidated here on record —
// it never counts toward a sensitive decision, and clearing it
// leaves the seat replaceable instead of deadlocking the round.
// An undecided round already past quorum — tie_break awaiting the
// maestro, or noted to the maestro, to the owner at the repair cap — is
// handled the same way inside this transaction: its sensitivity
// updates with the task, an unconfirmed verdict is invalidated on
// record, and the round reopens (task back to awaiting_review) so
// the seat is replaced and two confirmed verdicts complete it; no
// tie-break or owner decision can ride on the unconfirmed
// verdict. A tie-break/note to the maestro whose seats are all confirmed
// keeps its state — only its recorded sensitivity moves.
// Re-raising an already-sensitive task is idempotent, except that
// it reconciles an undecided round a pre-fix raise left behind.
func (s *Store) RaiseSensitivity(taskID, actor, reason string, now time.Time) (Task, error) {
	return s.RaiseSensitivityWithActions(taskID, actor, reason, nil, now)
}

// RaiseSensitivityWithActions is RaiseSensitivity carrying listed
// sensitive actions the raise discovered. A NEW listed action was
// never covered by an earlier owner approval, so the gate reopens
// and execution stops even on an approved task; re-raising only
// already-approved actions is idempotent.
func (s *Store) RaiseSensitivityWithActions(taskID, actor, reason string, actions []task.SensitiveAction, now time.Time) (Task, error) {
	if err := requireNow(now); err != nil {
		return Task{}, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, fmt.Errorf("store: sensitivity raise requires actor and a reason of at most 512 bytes")
	}
	normalized, err := task.NormalizeSensitiveActions(actions)
	if err != nil {
		return Task{}, fmt.Errorf("store: sensitivity raise: %w", err)
	}
	actions = normalized
	var updated Task
	err = s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		switch t.State {
		case TaskAccepted, TaskRejected, TaskCancelled, TaskOutcomeResolved:
			return &rejection{fmt.Errorf("%w: task %s is %s, classification is closed",
				ErrTaskTransition, taskID, t.State)}
		}
		from := t.Sensitivity
		already := from == task.SensitivitySensitive
		added := addedSensitiveActions(t.SensitiveActions, actions)
		t.SensitiveActions = mergeSensitiveActions(t.SensitiveActions, actions)
		t.Sensitivity = task.SensitivitySensitive
		// Raising sensitivity parks execution/review at the
		// owner gate in the same transaction (Task 9): the
		// widened review does not dispatch and no verdict
		// applies until the owner approves the now-sensitive
		// work. Already-approved sensitive work stays approved
		// only when the raise adds no new listed action — a new
		// action was never approved, so the gate reopens (and a
		// pending gate is replaced so its categories name the new
		// action too); a task already paused keeps its pause
		// source.
		if len(added) > 0 ||
			(t.OwnerApprovalState != task.OwnerApprovalPending &&
				t.OwnerApprovalState != task.OwnerApprovalApproved) {
			req, err := createApprovalTx(tx, ApprovalKindTaskSensitive, t.ID, t.ID, "",
				t.SensitiveActions, "sensitivity raised: "+reason, actor, now)
			if err != nil {
				return err
			}
			t.OwnerApprovalState = task.OwnerApprovalPending
			t.OwnerApprovalID = req.ID
			gateTaskTx(&t)
		}
		if err := updateTaskTx(tx, t, now); err != nil {
			return err
		}
		updated = t
		detail := map[string]any{"from": string(from),
			"to": string(task.SensitivitySensitive), "reason": reason,
			"approval_id": t.OwnerApprovalID, "state": string(t.State),
			"sensitive_actions": sensitiveActionNames(t.SensitiveActions),
			"added_actions":     sensitiveActionNames(added)}
		round, exists, err := latestRoundTx(tx, taskID)
		if err != nil {
			return err
		}
		reconciled := false
		undecided := round.State == ReviewOpen || round.State == ReviewTieBreak ||
			round.State == ReviewEscalatedOwner
		if exists && undecided &&
			round.ResultEnvelopeID == t.ResultEnvelopeID {
			required := task.SensitivitySensitive.RequiredReviewers()
			if round.Required > required {
				required = round.Required
			}
			assignments, err := assignmentsTx(tx, round.ID)
			if err != nil {
				return err
			}
			unconfirmed, err := unconfirmedSeatsTx(tx, assignments)
			if err != nil {
				return err
			}
			for _, a := range assignments {
				if a.Verdict == "" || !containsName(unconfirmed, a.Reviewer) {
					continue
				}
				if _, err := tx.Exec(
					`UPDATE review_assignments
					 SET verdict = '', verdict_envelope_id = '', verdict_at = NULL
					 WHERE round_id = ? AND reviewer = ?`,
					round.ID, a.Reviewer); err != nil {
					return err
				}
				if _, err := appendAuditTx(tx, actor, "review.verdict_invalidated", taskID,
					map[string]any{"round": round.Round, "reviewer": a.Reviewer,
						"verdict": string(a.Verdict), "envelope_id": a.VerdictEnvelopeID,
						"reason": "unconfirmed fingerprint after sensitivity raise"}, now); err != nil {
					return err
				}
				reconciled = true
			}
			detail["round"] = round.Round
			detail["required"] = required
			detail["seated"] = len(assignments)
			if len(unconfirmed) > 0 {
				detail["unconfirmed_seats"] = strings.Join(unconfirmed, ",")
			}
			// Past quorum with an unconfirmed seat, the round
			// cannot stay decidable: reopen it in this same
			// transaction (decision fields cleared, task back to
			// awaiting_review) so the invalidated seat is
			// replaced and the quorum completes on confirmed
			// verdicts only. All-confirmed rounds keep their
			// tie-break/note to the maestro; only sensitivity moves.
			if round.State != ReviewOpen && len(unconfirmed) > 0 {
				fromState := round.State
				if _, err := tx.Exec(
					`UPDATE review_rounds
					 SET required = ?, sensitivity = ?, state = ?,
					     decision = '', decided_by = '', closed_at = NULL
					 WHERE id = ?`,
					required, task.SensitivitySensitive, ReviewOpen, round.ID); err != nil {
					return err
				}
				if t.State == TaskAwaitingOwnerApproval || t.State == TaskPausedOwner {
					t.PausedFrom = TaskAwaitingReview
				} else {
					t.State = TaskAwaitingReview
				}
				if err := updateTaskTx(tx, t, now); err != nil {
					return err
				}
				updated = t
				if _, err := appendAuditTx(tx, actor, "review.round_reopened", taskID,
					map[string]any{"round": round.Round, "from_state": fromState,
						"unconfirmed_seats": strings.Join(unconfirmed, ","),
						"reason":            "unconfirmed fingerprint after sensitivity raise"}, now); err != nil {
					return err
				}
				detail["reopened"] = true
				detail["from_state"] = fromState
				reconciled = true
			} else if round.Required != required ||
				round.Sensitivity != task.SensitivitySensitive {
				if _, err := tx.Exec(
					`UPDATE review_rounds SET required = ?, sensitivity = ? WHERE id = ?`,
					required, task.SensitivitySensitive, round.ID); err != nil {
					return err
				}
				reconciled = true
			}
		}
		if already && t.OwnerApprovalState != task.OwnerApprovalPending {
			if reconciled {
				_, err = appendAuditTx(tx, actor, "review.round_widened", taskID, detail, now)
				return err
			}
			return nil // already sensitive and approved, nothing to reconcile
		}
		_, err = appendAuditTx(tx, actor, "task.sensitivity_raised", taskID, detail, now)
		return err
	})
	return updated, err
}

// applyVerdictTx records one review.verdict inside the accept
// transaction. Refusals (self-review, unassigned, wrong round or
// result, duplicate seat verdict, closed round) are audited and
// change nothing; the envelope still lands in the maestro inbox.
func applyVerdictTx(tx *sql.Tx, t Task, found bool, env protocol.Envelope, event TaskEvent, now time.Time, outcome TaskOutcome) (TaskOutcome, error) {
	outcome.Verdict = event.Verdict
	outcome.Round = event.Round
	if found {
		outcome.Task = t
	}
	decline := func(code string) (TaskOutcome, error) {
		outcome.Decline = code
		_, err := appendAuditTx(tx, env.From, "review.verdict_refused", env.TaskID,
			map[string]any{"envelope_id": env.ID, "reason": code,
				"verdict": string(event.Verdict), "round": event.Round,
				"result_ref": event.ResultRef, "state": string(t.State)}, now)
		return outcome, err
	}
	if !found {
		return decline("unknown_task")
	}
	if env.From == t.Assignee || containsName(t.PastAssignees, env.From) {
		return decline("self_review")
	}
	if code := gateDeclineCode(t); code != "" {
		return decline(code)
	}
	if t.OwnerApprovalState == task.OwnerApprovalPending {
		return decline("owner_approval_pending")
	}
	round, exists, err := latestRoundTx(tx, t.ID)
	if err != nil {
		return outcome, err
	}
	if !exists || round.State != ReviewOpen {
		return decline("round_closed")
	}
	if event.Round != round.Round || event.ResultRef != round.ResultEnvelopeID {
		return decline("wrong_round")
	}
	assignments, err := assignmentsTx(tx, round.ID)
	if err != nil {
		return outcome, err
	}
	var seat *ReviewAssignment
	for i := range assignments {
		if assignments[i].Reviewer == env.From {
			seat = &assignments[i]
		}
	}
	if seat == nil {
		return decline("not_assigned_reviewer")
	}
	if seat.Verdict != "" {
		return decline("duplicate_verdict")
	}
	if t.Sensitivity == task.SensitivitySensitive ||
		round.Sensitivity == task.SensitivitySensitive {
		// Seated under a lower classification is not eligibility
		// under sensitive: an unconfirmed reviewer's verdict is
		// refused on record and the seat stays unrecorded, hence
		// replaceable, instead of counting toward the decision.
		confirmed, err := confirmedReviewerTx(tx, env.From)
		if err != nil {
			return outcome, err
		}
		if !confirmed {
			return decline("unconfirmed_reviewer")
		}
	}
	if _, err := tx.Exec(
		`UPDATE review_assignments SET verdict = ?, verdict_envelope_id = ?, verdict_at = ?
		 WHERE round_id = ? AND reviewer = ?`,
		string(event.Verdict), env.ID, nanos(now), round.ID, env.From); err != nil {
		return outcome, err
	}
	seat.Verdict = event.Verdict
	seat.VerdictEnvelopeID = env.ID
	findingCodes := make([]string, len(event.FindingCodes))
	for i, code := range event.FindingCodes {
		findingCodes[i] = string(code)
	}
	if _, err := appendAuditTx(tx, env.From, "review.verdict", t.ID,
		map[string]any{"envelope_id": env.ID, "round": round.Round,
			"verdict": string(event.Verdict), "result_ref": event.ResultRef,
			"finding_codes": findingCodes}, now); err != nil {
		return outcome, err
	}
	recorded := 0
	verdicts := map[task.Verdict]int{}
	for _, a := range assignments {
		if a.Verdict != "" {
			recorded++
			verdicts[a.Verdict]++
		}
	}
	if round.Sensitivity == task.SensitivitySensitive {
		// Defense in depth for a round widened before this guard
		// existed: a recorded verdict from an unconfirmed seat
		// never completes a sensitive quorum. The round stays
		// open until a re-raise invalidates that verdict and the
		// seat is replaced.
		unconfirmed, err := unconfirmedSeatsTx(tx, assignments)
		if err != nil {
			return outcome, err
		}
		for _, a := range assignments {
			if a.Verdict != "" && containsName(unconfirmed, a.Reviewer) {
				recorded--
			}
		}
	}
	if recorded < round.Required {
		outcome.ReviewState = ReviewOpen
		outcome.Task = t
		return outcome, nil
	}
	// Quorum complete. Unanimous decides; a split is the maestro's
	// tie-break, never a silent majority.
	var decision task.Verdict
	for v, n := range verdicts {
		if n == round.Required {
			decision = v
		}
	}
	if decision == "" {
		round.State = ReviewTieBreak
		if err := updateRoundTx(tx, round, now, false); err != nil {
			return outcome, err
		}
		t.State = TaskAwaitingTieBreak
		if err := updateTaskTx(tx, t, now); err != nil {
			return outcome, err
		}
		outcome.ReviewState = ReviewTieBreak
		outcome.Task = t
		_, err := appendAuditTx(tx, "maestro", "review.tie_break_needed", t.ID,
			map[string]any{"round": round.Round, "result_ref": round.ResultEnvelopeID}, now)
		return outcome, err
	}
	state, err := applyReviewDecisionTx(tx, &t, &round, decision, "reviewers", now, false)
	if err != nil {
		return outcome, err
	}
	outcome.ReviewState = state
	outcome.Task = t
	return outcome, nil
}

func updateRoundTx(tx *sql.Tx, round ReviewRound, now time.Time, closed bool) error {
	var closedAt any
	if closed {
		closedAt = nanos(now)
	}
	_, err := tx.Exec(
		`UPDATE review_rounds SET state = ?, decision = ?, decided_by = ?, closed_at = ?
		 WHERE id = ?`,
		round.State, string(round.Decision), round.DecidedBy, closedAt, round.ID)
	return err
}

// applyReviewDecisionTx applies a decided outcome (unanimous
// verdicts, maestro tie-break, or owner decision) to task, round,
// and result disposition in the caller's transaction. A repair
// decision at the cap raises it to the owner instead — unless the
// owner themselves ordered it (ownerOverride), the one explicit
// exception, recorded as such.
func applyReviewDecisionTx(tx *sql.Tx, t *Task, round *ReviewRound, decision task.Verdict, decidedBy string, now time.Time, ownerOverride bool) (string, error) {
	switch decision {
	case task.VerdictAccept:
		round.State = ReviewAccepted
		t.State = TaskAccepted
		t.AcceptedResultEnvelopeID = round.ResultEnvelopeID
		if _, err := tx.Exec(
			`UPDATE task_results SET disposition = ? WHERE envelope_id = ?`,
			ResultAccepted, round.ResultEnvelopeID); err != nil {
			return "", err
		}
		if err := updateRoundTx(tx, *round, now, true); err != nil {
			return "", err
		}
		if err := updateTaskTx(tx, *t, now); err != nil {
			return "", err
		}
		if _, err := appendAuditTx(tx, decidedBy, "review.accepted", t.ID,
			map[string]any{"round": round.Round, "result_envelope_id": round.ResultEnvelopeID,
				"repair_rounds": t.RepairRounds}, now); err != nil {
			return "", err
		}
		_, err := appendAuditTx(tx, decidedBy, "task.result_accepted", t.ID,
			map[string]any{"envelope_id": round.ResultEnvelopeID, "assignee": t.Assignee}, now)
		return ReviewAccepted, err
	case task.VerdictReject:
		round.State = ReviewRejected
		t.State = TaskRejected
		if _, err := tx.Exec(
			`UPDATE task_results SET disposition = ? WHERE envelope_id = ?`,
			ResultReviewRejected, round.ResultEnvelopeID); err != nil {
			return "", err
		}
		if err := updateRoundTx(tx, *round, now, true); err != nil {
			return "", err
		}
		if err := updateTaskTx(tx, *t, now); err != nil {
			return "", err
		}
		_, err := appendAuditTx(tx, decidedBy, "review.rejected", t.ID,
			map[string]any{"round": round.Round, "result_envelope_id": round.ResultEnvelopeID}, now)
		return ReviewRejected, err
	case task.VerdictRepair:
		if t.RepairRounds >= MaxRepairRounds && !ownerOverride {
			round.State = ReviewEscalatedOwner
			t.State = TaskEscalatedOwner
			if err := updateRoundTx(tx, *round, now, false); err != nil {
				return "", err
			}
			if err := updateTaskTx(tx, *t, now); err != nil {
				return "", err
			}
			_, err := appendAuditTx(tx, decidedBy, "review.escalated_owner", t.ID,
				map[string]any{"round": round.Round,
					"result_envelope_id": round.ResultEnvelopeID,
					"repair_rounds":      t.RepairRounds}, now)
			return ReviewEscalatedOwner, err
		}
		t.RepairRounds++
		round.State = ReviewRepair
		t.State = TaskRepair
		progressAt := now.UTC()
		t.LastProgressAt = &progressAt
		if _, err := tx.Exec(
			`UPDATE task_results SET disposition = ? WHERE envelope_id = ?`,
			ResultRepairRequested, round.ResultEnvelopeID); err != nil {
			return "", err
		}
		t.ResultEnvelopeID = ""
		if err := updateRoundTx(tx, *round, now, true); err != nil {
			return "", err
		}
		if err := updateTaskTx(tx, *t, now); err != nil {
			return "", err
		}
		_, err := appendAuditTx(tx, decidedBy, "review.repair", t.ID,
			map[string]any{"round": round.Round, "repair_rounds": t.RepairRounds,
				"owner_override": ownerOverride}, now)
		return ReviewRepair, err
	}
	return "", fmt.Errorf("store: unknown review decision %q", decision)
}

// DecideReview records the maestro's tie-break on a split round,
// or the owner's decision on a repair-cap note to the maestro. The maestro
// cannot decide an owner note to the maestro, and a maestro repair at the
// cap raises it instead of ordering a third round; an owner repair
// is the one explicit cap exception. A sensitive round carrying a
// recorded verdict from an unconfirmed-fingerprint seat is never
// decidable here — the raise transaction invalidates such a
// verdict and reopens the round, and this guard is the defense in
// depth for a record that predates that handling: re-raising
// sensitivity reconciles it, deciding on it does not happen.
func (s *Store) DecideReview(taskID string, decision task.Verdict, actor, reason string, now time.Time) (Task, ReviewRound, error) {
	if err := requireNow(now); err != nil {
		return Task{}, ReviewRound{}, err
	}
	if !decision.Valid() {
		return Task{}, ReviewRound{}, fmt.Errorf("store: unknown review decision %q", decision)
	}
	if actor != "maestro" && actor != "owner" {
		return Task{}, ReviewRound{}, fmt.Errorf("store: review decision actor must be maestro or owner, got %q", actor)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, ReviewRound{}, fmt.Errorf("store: review decision requires a reason of at most 512 bytes")
	}
	var updated Task
	var round ReviewRound
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		r, exists, err := latestRoundTx(tx, taskID)
		if err != nil {
			return err
		}
		if !exists {
			return &rejection{fmt.Errorf("%w: task %s has no review round", ErrTaskTransition, taskID)}
		}
		round = r
		switch {
		case r.State == ReviewTieBreak && t.State == TaskAwaitingTieBreak:
			// Maestro tie-break (owner may also decide).
		case r.State == ReviewEscalatedOwner && t.State == TaskEscalatedOwner:
			if actor != "owner" {
				return &rejection{fmt.Errorf(
					"%w: task %s is raised to the owner; only the owner decides",
					ErrTaskTransition, taskID)}
			}
		default:
			return &rejection{fmt.Errorf("%w: task %s round %d is %s, nothing to decide",
				ErrTaskTransition, taskID, r.Round, r.State)}
		}
		if t.Sensitivity == task.SensitivitySensitive ||
			r.Sensitivity == task.SensitivitySensitive {
			assignments, err := assignmentsTx(tx, r.ID)
			if err != nil {
				return err
			}
			unconfirmed, err := unconfirmedSeatsTx(tx, assignments)
			if err != nil {
				return err
			}
			for _, a := range assignments {
				if a.Verdict != "" && containsName(unconfirmed, a.Reviewer) {
					return &rejection{fmt.Errorf(
						"%w: task %s sensitive round %d carries a verdict from unconfirmed reviewer %q; re-raise sensitivity to invalidate it and reopen the round",
						ErrTaskTransition, taskID, r.Round, a.Reviewer)}
				}
			}
		}
		r.Decision = decision
		r.DecidedBy = actor
		if _, err := appendAuditTx(tx, actor, "review.decided", taskID,
			map[string]any{"round": r.Round, "decision": string(decision),
				"reason": reason, "from_state": r.State}, now); err != nil {
			return err
		}
		if _, err := applyReviewDecisionTx(tx, &t, &r, decision, actor, now, actor == "owner"); err != nil {
			return err
		}
		updated = t
		round = r
		return nil
	})
	return updated, round, err
}

// ReplaceReviewer swaps one unrecorded seat for another eligible
// reviewer — the recovery when a seated reviewer vanishes or is
// revoked before recording, so a round cannot deadlock on an
// empty seat. A seat with a recorded verdict never moves: the
// verdict stands and independence is already spent. The maestro
// service sends the new seat their request afterwards.
func (s *Store) ReplaceReviewer(taskID, old, new string, actor, reason string, now time.Time) (ReviewDetail, error) {
	if err := requireNow(now); err != nil {
		return ReviewDetail{}, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ReviewDetail{}, fmt.Errorf("store: seat replacement requires actor and a reason of at most 512 bytes")
	}
	var detail ReviewDetail
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		round, exists, err := latestRoundTx(tx, taskID)
		if err != nil {
			return err
		}
		if !exists || round.State != ReviewOpen || t.State != TaskAwaitingReview {
			return &rejection{fmt.Errorf("%w: task %s has no open review round", ErrTaskTransition, taskID)}
		}
		assignments, err := assignmentsTx(tx, round.ID)
		if err != nil {
			return err
		}
		var seat *ReviewAssignment
		for i := range assignments {
			if assignments[i].Reviewer == old {
				seat = &assignments[i]
			}
			if assignments[i].Reviewer == new {
				return &rejection{fmt.Errorf("store: %q already holds a seat on task %s", new, taskID)}
			}
		}
		if seat == nil {
			return &rejection{fmt.Errorf("store: %q holds no seat on task %s", old, taskID)}
		}
		if seat.Verdict != "" {
			return &rejection{fmt.Errorf("%w: seat %q already recorded a verdict on task %s",
				ErrTaskTransition, old, taskID)}
		}
		if err := eligibleReviewerTx(tx, t, new); err != nil {
			return &rejection{err}
		}
		// In-place seat swap: the assignment row is never deleted
		// (append-only trigger); the audit entry below is the
		// history of who held the seat before.
		if _, err := tx.Exec(
			`UPDATE review_assignments SET reviewer = ?, requested_at = ?
			 WHERE round_id = ? AND reviewer = ?`,
			new, nanos(now), round.ID, old); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, actor, "review.seat_replaced", taskID,
			map[string]any{"round": round.Round, "from": old, "to": new,
				"reason": reason}, now); err != nil {
			return err
		}
		assignments, err = assignmentsTx(tx, round.ID)
		if err != nil {
			return err
		}
		detail = ReviewDetail{Round: round, Assignments: assignments}
		return nil
	})
	return detail, err
}

// OwnerExceptionCloseDetail reports the structural facts the
// owner-exception close was judged on, so the service surface can
// alert/notify with the same numbers the audit record carries.
type OwnerExceptionCloseDetail struct {
	Decision          task.Verdict
	Reason            string
	EligibleReviewers int
	RequiredReviewers int
	Round             int    // 0 when no round existed for the pending result
	RoundStateBefore  string // "none" or ReviewOpen
	ResultEnvelopeID  string
}

// structurallyEligibleReviewersTx counts reviewers who could take
// a seat for t's pending result on structural grounds alone:
// current role reviewer, unrevoked, never the executor or a past
// assignee, and — for sensitive work — fingerprint-confirmed with
// a skill version at or above the sensitive floor. Temporary
// occupation by another task is deliberately ignored: a busy
// reviewer is still part of an available quorum that will free
// up, so their busyness must never let an owner exception go around
// a quorum that structurally exists.
func structurallyEligibleReviewersTx(tx *sql.Tx, t Task) (int, error) {
	rows, err := tx.Query(`SELECT ` + memberColumns + ` FROM members ORDER BY name`)
	if err != nil {
		return 0, err
	}
	var members []Member
	for rows.Next() {
		member, err := scanMember(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		members = append(members, member)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	count := 0
	for _, member := range members {
		if member.Name == t.Assignee || containsName(t.PastAssignees, member.Name) {
			continue
		}
		if member.Revoked || member.CurrentRole != protocol.RoleReviewer {
			continue
		}
		if t.Sensitivity == task.SensitivitySensitive &&
			(!member.Confirmed || !protocol.SkillAllowsSensitive(member.SkillVersion)) {
			continue
		}
		count++
	}
	return count, nil
}

// OwnerExceptionClose is the owner's recorded exception for a
// result that structurally cannot be reviewed: the task awaits
// review with a pending result, no decidable round exists
// (tie-break/noted to the maestro rounds are not accepted and directed to
// DecideReview), no open round carries a recorded verdict, and
// the structurally eligible reviewers (see
// structurallyEligibleReviewersTx — temporary occupation ignored)
// number fewer than the required quorum. When a quorum is
// structurally available the close is not accepted outright: this
// path exists for a missing quorum, never as a shortcut around
// one. Only accept/reject are allowed — repair would order work
// no reviewer judged — and a recorded reason is mandatory. An
// open round with no verdicts is closed by the owner's decision;
// with no round, no round is fabricated. The full basis
// (decision, reason, eligible count, quorum, round state) is
// audited in the same transaction as the transition.
func (s *Store) OwnerExceptionClose(taskID string, decision task.Verdict, reason string, now time.Time) (Task, OwnerExceptionCloseDetail, error) {
	if err := requireNow(now); err != nil {
		return Task{}, OwnerExceptionCloseDetail{}, err
	}
	if decision != task.VerdictAccept && decision != task.VerdictReject {
		return Task{}, OwnerExceptionCloseDetail{}, fmt.Errorf(
			"store: owner exception close decision must be accept or reject, got %q (repair is not an owner exception)", decision)
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return Task{}, OwnerExceptionCloseDetail{}, fmt.Errorf(
			"store: owner exception close requires a recorded reason of at most 512 bytes")
	}
	var updated Task
	detail := OwnerExceptionCloseDetail{Decision: decision, Reason: reason, RoundStateBefore: "none"}
	err := s.withTxAudited(func(tx *sql.Tx) error {
		t, found, err := getTaskTx(tx, taskID)
		if err != nil {
			return err
		}
		if !found {
			return &rejection{fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)}
		}
		updated = t
		round, exists, err := latestRoundTx(tx, taskID)
		if err != nil {
			return err
		}
		// A decidable round is DecideReview's, whatever the task
		// state says: check it before the awaiting_review gate so
		// the decline names the right path.
		if exists && (round.State == ReviewTieBreak || round.State == ReviewEscalatedOwner) {
			return &rejection{fmt.Errorf(
				"%w: task %s round %d is %s and decidable; use review-decide, not the owner exception close",
				ErrTaskTransition, taskID, round.Round, round.State)}
		}
		if t.State != TaskAwaitingReview || t.ResultEnvelopeID == "" {
			return &rejection{fmt.Errorf("%w: task %s is %s, no result awaiting review",
				ErrTaskTransition, taskID, t.State)}
		}
		if t.OwnerApprovalState == task.OwnerApprovalPending {
			return &rejection{fmt.Errorf(
				"%w: task %s awaits owner approval %s; the owner exception close does not go around the gate",
				ErrOwnerGate, taskID, t.OwnerApprovalID)}
		}
		var disposition string
		err = tx.QueryRow(
			`SELECT disposition FROM task_results WHERE envelope_id = ?`,
			t.ResultEnvelopeID).Scan(&disposition)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && disposition != ResultPendingReview) {
			return &rejection{fmt.Errorf(
				"%w: task %s result %s is not pending review (disposition %q)",
				ErrTaskTransition, taskID, t.ResultEnvelopeID, disposition)}
		}
		if err != nil {
			return err
		}
		detail.ResultEnvelopeID = t.ResultEnvelopeID
		required := t.Sensitivity.RequiredReviewers()
		var openRound *ReviewRound
		if exists {
			switch {
			case round.ResultEnvelopeID != t.ResultEnvelopeID &&
				round.State == ReviewOpen:
				return &rejection{fmt.Errorf(
					"%w: task %s round %d is open for a different result %s; resolve that round first",
					ErrTaskTransition, taskID, round.Round, round.ResultEnvelopeID)}
			case round.ResultEnvelopeID == t.ResultEnvelopeID &&
				round.State == ReviewOpen:
				assignments, err := assignmentsTx(tx, round.ID)
				if err != nil {
					return err
				}
				for _, a := range assignments {
					if a.Verdict != "" {
						return &rejection{fmt.Errorf(
							"%w: task %s round %d already carries a recorded verdict from %q; the owner exception close never overrides a recorded verdict",
							ErrTaskTransition, taskID, round.Round, a.Reviewer)}
					}
				}
				r := round
				openRound = &r
				detail.Round = round.Round
				detail.RoundStateBefore = round.State
				if round.Required > required {
					required = round.Required
				}
			case round.ResultEnvelopeID == t.ResultEnvelopeID:
				return &rejection{fmt.Errorf(
					"%w: task %s round %d is %s for the pending result, nothing for the owner exception to close",
					ErrTaskTransition, taskID, round.Round, round.State)}
			}
		}
		eligible, err := structurallyEligibleReviewersTx(tx, t)
		if err != nil {
			return err
		}
		detail.EligibleReviewers = eligible
		detail.RequiredReviewers = required
		if eligible >= required {
			return &rejection{fmt.Errorf(
				"%w: task %s has %d structurally eligible reviewers for a quorum of %d; the quorum is available, use review-open, not the owner exception close",
				ErrTaskTransition, taskID, eligible, required)}
		}
		if _, err := appendAuditTx(tx, "owner", "review.owner_exception_close", taskID,
			map[string]any{
				"decision": string(decision), "reason": reason,
				"result_envelope_id": t.ResultEnvelopeID,
				"eligible_reviewers": eligible,
				"required_reviewers": required,
				"round":              detail.Round,
				"round_state_before": detail.RoundStateBefore,
				"sensitivity":        string(t.Sensitivity),
				"executor":           t.Assignee,
			}, now); err != nil {
			return err
		}
		if openRound != nil {
			openRound.Decision = decision
			openRound.DecidedBy = "owner"
			if _, err := applyReviewDecisionTx(tx, &t, openRound, decision, "owner", now, true); err != nil {
				return err
			}
			updated = t
			return nil
		}
		// No round existed: apply the outcome directly, fabricating
		// no review round that never sat.
		if decision == task.VerdictAccept {
			t.State = TaskAccepted
			t.AcceptedResultEnvelopeID = t.ResultEnvelopeID
			if _, err := tx.Exec(
				`UPDATE task_results SET disposition = ? WHERE envelope_id = ?`,
				ResultAccepted, t.ResultEnvelopeID); err != nil {
				return err
			}
			if err := updateTaskTx(tx, t, now); err != nil {
				return err
			}
			if _, err := appendAuditTx(tx, "owner", "task.result_accepted", t.ID,
				map[string]any{"envelope_id": t.ResultEnvelopeID, "assignee": t.Assignee,
					"owner_exception": true}, now); err != nil {
				return err
			}
		} else {
			t.State = TaskRejected
			if _, err := tx.Exec(
				`UPDATE task_results SET disposition = ? WHERE envelope_id = ?`,
				ResultReviewRejected, t.ResultEnvelopeID); err != nil {
				return err
			}
			if err := updateTaskTx(tx, t, now); err != nil {
				return err
			}
		}
		updated = t
		return nil
	})
	return updated, detail, err
}
