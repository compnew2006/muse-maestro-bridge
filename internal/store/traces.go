package store

import (
	"database/sql"
	"fmt"
	"time"

	"muse-maestro-bridge/internal/memory"
	"muse-maestro-bridge/internal/protocol"
)

// Trace is one collaboration-trace edge at the maestro (RoMem-lite,
// ADR-0002): who handed what to whom, when, under which scope.
// Metadata only — payload content never rests here; the maestro
// cannot read sealed peer payloads and must not accumulate them.
// Kind is the envelope type for message traces, or
// TraceMemoryCited for a reuse citation recorded from a result or
// verdict addressed to the maestro.
type Trace struct {
	Seq           int64
	At            time.Time
	Kind          string
	From          string
	To            string // empty for citations (the cited answer's author is in its own trace)
	EnvelopeID    string
	TaskID        string
	Scope         protocol.Scope
	RefEnvelopeID string // cited answer envelope ID, citations only
}

// TraceMemoryCited is the trace kind for a scoped answer cited in
// later work — the reuse instrument ADR-0002 requires measuring
// before any insight distillation is built.
const TraceMemoryCited = "memory.cited"

// insertTraceTx records the trace for an accepted envelope inside
// the accept transaction, so a crash cannot queue mail without its
// trace or trace mail that was never accepted. Duplicates return
// before this point and leave no second trace.
func insertTraceTx(tx *sql.Tx, env protocol.Envelope, now time.Time) error {
	if !memory.IsTraceType(env.Type) {
		return nil
	}
	_, err := tx.Exec(
		`INSERT INTO traces (at, kind, from_member, to_member, envelope_id, task_id, scope, ref_envelope_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, '')`,
		nanos(now), string(env.Type), env.From, env.To, env.ID, env.TaskID, string(env.Scope))
	return err
}

// RecordCitation records that the envelope envelopeID (a task.result
// or review.verdict the maestro could open) cited the scoped answer
// refEnvelopeID. The citation is traced whether or not it matches a
// recorded answer; MemoryReuseStats separates matched reuse from
// unmatched citations so a fabricated or mistyped ID cannot inflate
// the reuse count.
func (s *Store) RecordCitation(from, envelopeID, taskID, refEnvelopeID string, now time.Time) error {
	if err := requireNow(now); err != nil {
		return err
	}
	if from == "" || envelopeID == "" || refEnvelopeID == "" {
		return fmt.Errorf("store: citation needs from, envelope and cited answer ids")
	}
	return s.withTx(func(tx *sql.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO traces (at, kind, from_member, to_member, envelope_id, task_id, scope, ref_envelope_id)
			 VALUES (?, ?, ?, '', ?, ?, '', ?)`,
			nanos(now), TraceMemoryCited, from, envelopeID, taskID, refEnvelopeID)
		return err
	})
}

// ListTraces returns traces after afterSeq (0 = from the start),
// oldest first, capped at limit (default 100, max 1000).
func (s *Store) ListTraces(afterSeq int64, limit int) ([]Trace, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT seq, at, kind, from_member, to_member, envelope_id, task_id, scope, ref_envelope_id
		 FROM traces WHERE seq > ? ORDER BY seq LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var traces []Trace
	for rows.Next() {
		var tr Trace
		var at int64
		var scope string
		if err := rows.Scan(&tr.Seq, &at, &tr.Kind, &tr.From, &tr.To,
			&tr.EnvelopeID, &tr.TaskID, &scope, &tr.RefEnvelopeID); err != nil {
			return nil, err
		}
		tr.At = fromNanos(at)
		tr.Scope = protocol.Scope(scope)
		traces = append(traces, tr)
	}
	return traces, rows.Err()
}

// MemoryReuseStats is the RoMem-lite measurement report: memory
// exchanges, and how many scoped answers were cited in later work
// (reused) versus never cited (ignored). It is reported before any
// insight distillation is built; the paper's transfer to one
// owner's accounts is measured, not assumed (ADR-0002).
type MemoryReuseStats struct {
	Asks               int
	Answers            int
	Refusals           int
	Citations          int // citation traces recorded
	ReusedAnswers      int // distinct recorded answers cited at least once
	IgnoredAnswers     int // recorded answers never cited
	UnmatchedCitations int // citations naming no recorded answer
	// ScopeBreachCitations counts citations by a member outside
	// the cited answer's scope (private: asker only; pairwise:
	// the pair). Subteam membership lives in the sealed answer,
	// so subteam citations cannot be judged at the maestro.
	ScopeBreachCitations int
}

// MemoryReuseStats computes the reuse report from the trace log.
func (s *Store) MemoryReuseStats() (MemoryReuseStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var stats MemoryReuseStats
	count := func(query string, into *int) error {
		return s.db.QueryRow(query).Scan(into)
	}
	for _, c := range []struct {
		query string
		into  *int
	}{
		{`SELECT COUNT(*) FROM traces WHERE kind = 'memory.ask'`, &stats.Asks},
		{`SELECT COUNT(*) FROM traces WHERE kind = 'memory.answer'`, &stats.Answers},
		{`SELECT COUNT(*) FROM traces WHERE kind = 'memory.refuse'`, &stats.Refusals},
		{`SELECT COUNT(*) FROM traces WHERE kind = 'memory.cited'`, &stats.Citations},
		{`SELECT COUNT(DISTINCT ref_envelope_id) FROM traces
		  WHERE kind = 'memory.cited'
		    AND ref_envelope_id IN (SELECT envelope_id FROM traces WHERE kind = 'memory.answer')`,
			&stats.ReusedAnswers},
		{`SELECT COUNT(*) FROM traces
		  WHERE kind = 'memory.cited'
		    AND ref_envelope_id NOT IN (SELECT envelope_id FROM traces WHERE kind = 'memory.answer')`,
			&stats.UnmatchedCitations},
		{`SELECT COUNT(*) FROM traces c
		  JOIN traces a ON a.kind = 'memory.answer' AND a.envelope_id = c.ref_envelope_id
		  WHERE c.kind = 'memory.cited' AND (
		    (a.scope = 'private' AND c.from_member != a.to_member) OR
		    (a.scope = 'pairwise' AND c.from_member != a.from_member AND c.from_member != a.to_member))`,
			&stats.ScopeBreachCitations},
	} {
		if err := count(c.query, c.into); err != nil {
			return MemoryReuseStats{}, err
		}
	}
	stats.IgnoredAnswers = stats.Answers - stats.ReusedAnswers
	return stats, nil
}
