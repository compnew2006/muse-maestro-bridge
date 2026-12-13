package store

import (
	"time"

	"muse-maestro-bridge/internal/task"
)

// Agent Contract Protocol record helpers (ADR-0008): the
// effective contract of a task record and the durable
// gate-return log (false_commits) of results the verification
// gate returned. A false commit is a completion claim the gate
// returned — missing/invalid evidence or a context-handle
// mismatch. An honest structured error is returned too and kept
// in the same log with its code (honest_error_reported), but it
// is correct behaviour, not a false commit: it is distinguished
// in the record (FalseCommit.Honest), excluded from the
// false-commit headline count, and alerted under its own kind.

// EffectiveContract returns the contract a task runs under and
// whether its stored assign payload declared one. A legacy
// payload without a contract (or one that no longer parses)
// yields the deterministic default for the task id — the same
// contract sendAssign puts on the wire — with declared=false.
func EffectiveContract(t Task) (task.Contract, bool) {
	assign, err := task.ParseAssign(t.AssignPayload)
	if err != nil {
		return task.DefaultContract(t.ID), false
	}
	return task.EffectiveContract(assign, t.ID), assign.Contract != nil
}

// FalseCommit is one gate return in the false-commit log: the
// task and envelope, who submitted it, the structured code it
// was returned with, and when. Detail is the gate's reason (for
// an honest error, the member's own code and detail). Honest
// marks an honest structured error: recorded with its code, but
// not a false commit and not in the headline count.
type FalseCommit struct {
	TaskID     string
	EnvelopeID string
	From       string
	Code       task.ErrorCode
	Detail     string
	Honest     bool
	At         time.Time
}

// FalseCommits returns the gate-return log oldest first,
// optionally filtered to one task (taskID "" = all tasks).
// Honest-error returns are included, marked Honest; use
// CountFalseCommits for the false-commit headline number.
func (s *Store) FalseCommits(taskID string) ([]FalseCommit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT task_id, envelope_id, from_member, code, detail, at
		FROM false_commits`
	var args []any
	if taskID != "" {
		query += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	query += ` ORDER BY seq`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var commits []FalseCommit
	for rows.Next() {
		var commit FalseCommit
		var at int64
		if err := rows.Scan(&commit.TaskID, &commit.EnvelopeID,
			&commit.From, &commit.Code, &commit.Detail, &at); err != nil {
			return nil, err
		}
		commit.Honest = commit.Code == task.ErrCodeHonestError
		commit.At = fromNanos(at)
		commits = append(commits, commit)
	}
	return commits, rows.Err()
}

// countGateReturns counts log rows for one task (or all),
// honest-error returns included or excluded by honestOnly:
// honestOnly=true counts only honest errors, false counts only
// false commits.
func (s *Store) countGateReturns(taskID string, honestOnly bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	op := "!="
	if honestOnly {
		op = "="
	}
	query := `SELECT COUNT(*) FROM false_commits WHERE code ` + op + ` ?`
	args := []any{string(task.ErrCodeHonestError)}
	if taskID != "" {
		query += ` AND task_id = ?`
		args = append(args, taskID)
	}
	var count int
	err := s.db.QueryRow(query, args...).Scan(&count)
	return count, err
}

// CountFalseCommits counts returned false commits — completion
// claims the gate returned — for one task or (taskID "") across
// the whole log: the status surface number. Honest structured
// errors are not false commits and are excluded; see
// CountHonestErrors.
func (s *Store) CountFalseCommits(taskID string) (int, error) {
	return s.countGateReturns(taskID, false)
}

// CountHonestErrors counts honest structured errors the gate
// returned, for one task or (taskID "") across the whole log:
// recorded with their codes, never counted as false commits.
func (s *Store) CountHonestErrors(taskID string) (int, error) {
	return s.countGateReturns(taskID, true)
}
