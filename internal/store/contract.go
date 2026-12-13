package store

import (
	"time"

	"muse-maestro-bridge/internal/task"
)

// Agent Contract Protocol record helpers (ADR-0008): the
// effective contract of a task record and the durable
// false-commit log of results the verification gate returned.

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

// FalseCommit is one returned result in the false-commit log:
// the task and envelope, who submitted it, the structured code
// it was returned with, and when. Detail is the gate's reason
// (for an honest error, the member's own code and detail).
type FalseCommit struct {
	TaskID     string
	EnvelopeID string
	From       string
	Code       task.ErrorCode
	Detail     string
	At         time.Time
}

// FalseCommits returns the false-commit log oldest first,
// optionally filtered to one task (taskID "" = all tasks).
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
		commit.At = fromNanos(at)
		commits = append(commits, commit)
	}
	return commits, rows.Err()
}

// CountFalseCommits counts returned false commits, for one task
// or (taskID "") across the whole log: the status surface number.
func (s *Store) CountFalseCommits(taskID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	var err error
	if taskID == "" {
		err = s.db.QueryRow(`SELECT COUNT(*) FROM false_commits`).Scan(&count)
	} else {
		err = s.db.QueryRow(
			`SELECT COUNT(*) FROM false_commits WHERE task_id = ?`,
			taskID).Scan(&count)
	}
	return count, err
}
