// Package store is the maestro's durable state in SQLite
// (modernc.org/sqlite, pure Go, WAL, synchronous=FULL): the roster,
// the durable message queue, hash-only invites, idempotency dedup,
// the append-only hash-chained audit log with external anchors,
// alerts, backup/restore, and retention.
//
// The audit log is append-only in two layers: SQLite triggers abort
// UPDATE and (outside a retention transaction) DELETE, and every
// entry hashes the previous entry's hash, so an outside sender who edits
// the file directly is caught by VerifyAudit — provided the owner
// periodically anchors the chain head outside the maestro (ADR-0006:
// the chain alone cannot catch a compromised maestro that recomputes
// it; the external anchor is what makes later changes visible).
//
// No secrets rest here: invite secrets and mailbox tokens are never
// stored (hashes only), private keys never enter this package, and
// audit details are not accepted if they carry secret-looking keys.
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Schema v2 adds the collaboration-trace log (Task 6, RoMem-lite);
// v3 adds the task lifecycle record (Task 7); v4 adds the review
// loop record (Task 8: rounds, assignments, repair count); v5 adds
// owner approval gates and override events (Task 9); v6 adds the
// artifact registry (Task 10: versions, chunks, canonical copy);
// v7 adds the long-project record (Task 11); v8 adds separate
// last-announce / last-heartbeat stamps on the roster (presence,
// owner addition 2026-12-13) — pre-v8 rows keep NULL for both until
// the member next announces/heartbeats, never a fabricated stamp.
// v9 adds the false-commit log (Agent Contract Protocol,
// ADR-0008): results the verification gate returned, append-only.
// v10 adds the effects log (ADR-0009 phase 2): proposed effects
// with their deterministic decision, and execution confirmations,
// both append-only. v11 adds per-effect owner decisions and the
// effect freeze log (ADR-0009 phase 3), both append-only; the
// effective decision and freeze state are derived, never updated
// in place. v12 adds member_aliases (member rename, ADR-0011):
// the old name stays reserved, routing in-flight mail and
// refusing invite/join/rename onto it, until owner-approved
// release. v13 (evidence access/retention, ADR-0012) makes the
// false_commits/effects/effect_confirmations/effect-owner-decision/
// effect-freeze no-update triggers
// retention-guard-gated, like audit/traces deletion already was,
// so an owner-approved evidence purge can redact free-text detail
// inside its transaction and nowhere else. v14 (finite evidence
// retention, ADR-0013) adds tasks.closed_at (when a task entered
// a purgeable terminal state; backfilled from updated_at for
// already-terminal tasks, with the warning grace protecting them
// from surprise deletion), the evidence lifecycle record
// (warning/hold/purge stamps per task), and the member deletion
// order/ack record. v15 (instant join, ADR-0015) adds
// invites.instant and invites.expected_fingerprint; older invites
// default to non-instant with no expectation, never retro-confirmed.
// Opening an older database migrates it in place: the DDL below is
// idempotent, so the new tables and triggers appear and the
// version stamp advances; no older data is touched, except that a
// pre-Task-9 sensitive task still in flight is parked at the owner
// gate on migration — sensitive work never rides an upgrade past
// the approval it never had.
const schemaVersion = 15

// Store is the maestro's SQLite state. All operations are serialized
// through one connection and one mutex: the audit hash chain and
// invite redemption need a single writer, and team scale makes that
// free.
type Store struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

// Open creates or opens the store at path (parent directory created
// 0700, database file 0600), applies the schema, and returns it.
// The file carries roster, queue ciphertext, and the audit log, so
// it is owner-only like the backup copies of it.
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("store: create directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path}
	for _, pragma := range []string{
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=FULL`,
		`PRAGMA busy_timeout=5000`,
		`PRAGMA foreign_keys=ON`,
		// Deleted evidence content is overwritten in place, not
		// left readable in freelist pages (ADR-0013). Backups,
		// snapshots, and storage media remain outside this.
		`PRAGMA secure_delete=ON`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: %s: %w", pragma, err)
		}
	}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if path != ":memory:" {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			// Best effort: -wal/-shm may not exist yet.
			_ = os.Chmod(path+suffix, 0o600)
		}
	}
	return s, nil
}

// Close closes the store. Queued mail and audit survive in the file.
func (s *Store) Close() error { return s.db.Close() }

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

func (s *Store) migrate() error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS meta (
			key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS members (
			name TEXT PRIMARY KEY,
			identity_role TEXT NOT NULL,
			default_role TEXT NOT NULL,
			current_role TEXT NOT NULL,
			signing_public_key BLOB NOT NULL,
			encryption_public_key BLOB NOT NULL,
			fingerprint TEXT NOT NULL,
			confirmed INTEGER NOT NULL DEFAULT 0,
			revoked INTEGER NOT NULL DEFAULT 0,
			skill_version TEXT NOT NULL DEFAULT '',
			capabilities TEXT NOT NULL DEFAULT '[]',
			joined_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_seen_at INTEGER,
			last_announce_at INTEGER,
			last_heartbeat_at INTEGER)`,
		`CREATE TABLE IF NOT EXISTS invites (
			hash BLOB PRIMARY KEY,
			member TEXT NOT NULL,
			role TEXT NOT NULL,
			expires_at INTEGER NOT NULL,
			consumed_at INTEGER,
			revoked INTEGER NOT NULL DEFAULT 0,
			instant INTEGER NOT NULL DEFAULT 0,
			expected_fingerprint TEXT NOT NULL DEFAULT '')`,
		// Member rename aliases (ADR-0011, schema v12): one row per
		// renamed-away name. state=reserved routes in-flight mail
		// and blocks invite/join/rename onto the old name;
		// state=released (explicit owner-approved act) frees it.
		// Rows are history: never deleted.
		`CREATE TABLE IF NOT EXISTS member_aliases (
			old_name TEXT PRIMARY KEY,
			new_name TEXT NOT NULL,
			state TEXT NOT NULL,
			renamed_at INTEGER NOT NULL,
			released_at INTEGER,
			approval_id TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX IF NOT EXISTS member_aliases_new
			ON member_aliases (new_name, state)`,
		`CREATE TABLE IF NOT EXISTS dedup (
			from_member TEXT NOT NULL,
			idempotency_key TEXT NOT NULL,
			envelope_id TEXT NOT NULL,
			wire_hash BLOB NOT NULL,
			seen_at INTEGER NOT NULL,
			PRIMARY KEY (from_member, idempotency_key))`,
		`CREATE UNIQUE INDEX IF NOT EXISTS dedup_envelope
			ON dedup (from_member, envelope_id)`,
		`CREATE TABLE IF NOT EXISTS queue (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			envelope_id TEXT NOT NULL,
			from_member TEXT NOT NULL,
			to_member TEXT NOT NULL,
			type TEXT NOT NULL,
			task_id TEXT NOT NULL DEFAULT '',
			wire BLOB NOT NULL,
			status TEXT NOT NULL,
			enqueued_at INTEGER NOT NULL,
			forwarded_at INTEGER,
			acked_at INTEGER,
			attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX IF NOT EXISTS queue_pending
			ON queue (to_member, acked_at, seq)`,
		`CREATE TABLE IF NOT EXISTS audit (
			seq INTEGER PRIMARY KEY,
			at INTEGER NOT NULL,
			actor TEXT NOT NULL,
			kind TEXT NOT NULL,
			subject TEXT NOT NULL,
			detail TEXT NOT NULL,
			prev_hash BLOB NOT NULL,
			hash BLOB NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS audit_checkpoints (
			seq INTEGER PRIMARY KEY,
			hash BLOB NOT NULL,
			prev_checkpoint_seq INTEGER NOT NULL,
			prev_checkpoint_hash BLOB NOT NULL,
			created_at INTEGER NOT NULL,
			reason TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS retention_guard (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			active INTEGER NOT NULL DEFAULT 0)`,
		`INSERT OR IGNORE INTO retention_guard (id, active) VALUES (1, 0)`,
		// Append-only, enforced in the database itself: updates
		// never, deletes only inside a retention transaction that
		// first records a checkpoint (see ApplyRetention).
		`CREATE TRIGGER IF NOT EXISTS audit_no_update
			BEFORE UPDATE ON audit
			BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS audit_no_delete
			BEFORE DELETE ON audit
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS checkpoint_no_update
			BEFORE UPDATE ON audit_checkpoints
			BEGIN SELECT RAISE(ABORT, 'audit checkpoints are append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS checkpoint_no_delete
			BEFORE DELETE ON audit_checkpoints
			BEGIN SELECT RAISE(ABORT, 'audit checkpoints are append-only'); END`,
		`CREATE TABLE IF NOT EXISTS wake_claims (
			key TEXT PRIMARY KEY, claimed_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS alerts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			member TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			acknowledged_at INTEGER)`,
		`CREATE INDEX IF NOT EXISTS alerts_open
			ON alerts (kind, member, acknowledged_at)`,
		// Collaboration traces (RoMem-lite): metadata-only edges
		// for memory exchanges and handoff/review, plus reuse
		// citations. Append-only like the audit log; retention
		// deletes expired traces only, inside its guard.
		`CREATE TABLE IF NOT EXISTS traces (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			at INTEGER NOT NULL,
			kind TEXT NOT NULL,
			from_member TEXT NOT NULL,
			to_member TEXT NOT NULL DEFAULT '',
			envelope_id TEXT NOT NULL,
			task_id TEXT NOT NULL DEFAULT '',
			scope TEXT NOT NULL DEFAULT '',
			ref_envelope_id TEXT NOT NULL DEFAULT '')`,
		`CREATE INDEX IF NOT EXISTS traces_kind
			ON traces (kind, envelope_id)`,
		`CREATE TRIGGER IF NOT EXISTS traces_no_update
			BEFORE UPDATE ON traces
			BEGIN SELECT RAISE(ABORT, 'trace log is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS traces_no_delete
			BEFORE DELETE ON traces
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'trace log is append-only'); END`,
		// Task lifecycle (Task 7): the maestro's record of every
		// assignment and transition. assign_payload is the
		// maestro-originated brief (needed verbatim for
		// reassignment; sealed on the wire, never audited).
		// task_results is append-only: every result envelope ever
		// submitted, with its disposition — late results are logged
		// there and never substitute the accepted one. Tasks are
		// never retention-deleted; their history is the record.
		`CREATE TABLE IF NOT EXISTS tasks (
			task_id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			mode TEXT NOT NULL,
			sensitivity TEXT NOT NULL,
			side_effect_class TEXT NOT NULL,
			state TEXT NOT NULL,
			assignee TEXT NOT NULL DEFAULT '',
			candidates TEXT NOT NULL DEFAULT '[]',
			excluded TEXT NOT NULL DEFAULT '[]',
			past_assignees TEXT NOT NULL DEFAULT '[]',
			attempt INTEGER NOT NULL DEFAULT 0,
			assign_payload BLOB NOT NULL,
			deadline INTEGER,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			assigned_at INTEGER,
			accepted_at INTEGER,
			last_progress_at INTEGER,
			stuck_at INTEGER,
			stuck_reason TEXT NOT NULL DEFAULT '',
			stuck_from TEXT NOT NULL DEFAULT '',
			result_envelope_id TEXT NOT NULL DEFAULT '',
			accepted_result_envelope_id TEXT NOT NULL DEFAULT '',
			outcome_resolution TEXT NOT NULL DEFAULT '',
			repair_rounds INTEGER NOT NULL DEFAULT 0,
			classification_reason TEXT NOT NULL DEFAULT '',
			sensitive_actions TEXT NOT NULL DEFAULT '[]',
			owner_approval_state TEXT NOT NULL DEFAULT 'not_required',
			owner_approval_id TEXT NOT NULL DEFAULT '',
			paused_from TEXT NOT NULL DEFAULT '',
			pause_source TEXT NOT NULL DEFAULT '',
			pause_reason TEXT NOT NULL DEFAULT '',
			narrowed_scope TEXT NOT NULL DEFAULT '',
			plan_revision INTEGER NOT NULL DEFAULT 1,
			closed_at INTEGER)`,
		`CREATE INDEX IF NOT EXISTS tasks_state
			ON tasks (state, created_at)`,
		`CREATE INDEX IF NOT EXISTS tasks_assignee
			ON tasks (assignee, state)`,
		`CREATE TABLE IF NOT EXISTS task_results (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL,
			envelope_id TEXT NOT NULL UNIQUE,
			from_member TEXT NOT NULL,
			disposition TEXT NOT NULL,
			at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS task_results_task
			ON task_results (task_id, seq)`,
		`CREATE TRIGGER IF NOT EXISTS task_results_no_delete
			BEFORE DELETE ON task_results
			BEGIN SELECT RAISE(ABORT, 'task result log is append-only'); END`,
		// False-commit log (ADR-0008): every result the
		// verification gate returned — missing/invalid evidence,
		// context-handle mismatch, honest structured error —
		// with its structured code; honest-error rows are
		// distinguished by their code and excluded from the
		// false-commit count. Append-only history like
		// task_results; one row per returned envelope, so a
		// duplicate redelivery cannot inflate the count.
		`CREATE TABLE IF NOT EXISTS false_commits (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL,
			envelope_id TEXT NOT NULL UNIQUE,
			from_member TEXT NOT NULL,
			code TEXT NOT NULL,
			detail TEXT NOT NULL DEFAULT '',
			at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS false_commits_task
			ON false_commits (task_id, seq)`,
		`CREATE INDEX IF NOT EXISTS false_commits_member
			ON false_commits (from_member, seq)`,
		`CREATE TRIGGER IF NOT EXISTS false_commits_no_update
			BEFORE UPDATE ON false_commits
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'false-commit log is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS false_commits_no_delete
			BEFORE DELETE ON false_commits
			BEGIN SELECT RAISE(ABORT, 'false-commit log is append-only'); END`,
		// Effects log (ADR-0009 phase 2): one row per proposed
		// effect with the monitor's deterministic decision and
		// the rule that decided; one confirmation row per allowed
		// effect the member executed. Append-only like
		// false_commits; UNIQUE(task_id, idempotency_key) makes a
		// redelivered proposal the same effect, never a second.
		`CREATE TABLE IF NOT EXISTS effects (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL,
			envelope_id TEXT NOT NULL,
			from_member TEXT NOT NULL,
			effect_type TEXT NOT NULL,
			description TEXT NOT NULL,
			target TEXT NOT NULL,
			idempotency_key TEXT NOT NULL,
			decision TEXT NOT NULL,
			code TEXT NOT NULL DEFAULT '',
			rule TEXT NOT NULL,
			at INTEGER NOT NULL,
			UNIQUE (task_id, idempotency_key))`,
		`CREATE INDEX IF NOT EXISTS effects_task
			ON effects (task_id, seq)`,
		`CREATE TRIGGER IF NOT EXISTS effects_no_update
			BEFORE UPDATE ON effects
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effects log is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS effects_no_delete
			BEFORE DELETE ON effects
			BEGIN SELECT RAISE(ABORT, 'effects log is append-only'); END`,
		`CREATE TABLE IF NOT EXISTS effect_confirmations (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			effect_seq INTEGER NOT NULL UNIQUE,
			task_id TEXT NOT NULL,
			envelope_id TEXT NOT NULL,
			from_member TEXT NOT NULL,
			receipt TEXT NOT NULL,
			at INTEGER NOT NULL)`,
		`CREATE TRIGGER IF NOT EXISTS effect_confirmations_no_update
			BEFORE UPDATE ON effect_confirmations
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effect confirmations are append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS effect_confirmations_no_delete
			BEFORE DELETE ON effect_confirmations
			BEGIN SELECT RAISE(ABORT, 'effect confirmations are append-only'); END`,
		// Per-effect owner decisions (ADR-0009 phase 3): one row
		// per decided effect approval, bound to that one effect
		// and that one approval. The effects row keeps its
		// original needs_approval decision forever; the effective
		// decision is derived from this row (approved → allow,
		// rejected → deny effect_owner_rejected).
		`CREATE TABLE IF NOT EXISTS effect_owner_decisions (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			effect_seq INTEGER NOT NULL UNIQUE,
			approval_id TEXT NOT NULL UNIQUE,
			decision TEXT NOT NULL,
			decided_by TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			at INTEGER NOT NULL)`,
		`CREATE TRIGGER IF NOT EXISTS effect_owner_decisions_no_update
			BEFORE UPDATE ON effect_owner_decisions
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effect owner decisions are append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS effect_owner_decisions_no_delete
			BEFORE DELETE ON effect_owner_decisions
			BEGIN SELECT RAISE(ABORT, 'effect owner decisions are append-only'); END`,
		// Effect freeze log (ADR-0009 phase 3): owner freeze /
		// unfreeze events per scope (global, member, task). The
		// current state is the latest event per scope+subject;
		// history is never rewritten.
		`CREATE TABLE IF NOT EXISTS effect_freezes (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			scope TEXT NOT NULL,
			subject TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL,
			actor TEXT NOT NULL,
			reason TEXT NOT NULL,
			at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS effect_freezes_scope
			ON effect_freezes (scope, subject, seq)`,
		`CREATE TRIGGER IF NOT EXISTS effect_freezes_no_update
			BEFORE UPDATE ON effect_freezes
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effect freeze log is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS effect_freezes_no_delete
			BEFORE DELETE ON effect_freezes
			BEGIN SELECT RAISE(ABORT, 'effect freeze log is append-only'); END`,
		// Effect redecisions (ADR-0009 phase 3 review): a
		// transient deny (freeze/pause/gate) is not a life
		// sentence for the idempotency key. When the cause is
		// gone and the member re-proposes, the monitor records
		// a fresh decision here; the original effects row is
		// never updated and the effective decision derives
		// from the latest redecision (owner decision wins).
		`CREATE TABLE IF NOT EXISTS effect_redecisions (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			effect_seq INTEGER NOT NULL,
			decision TEXT NOT NULL,
			code TEXT NOT NULL DEFAULT '',
			rule TEXT NOT NULL,
			approval_id TEXT NOT NULL DEFAULT '',
			at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS effect_redecisions_effect
			ON effect_redecisions (effect_seq, seq)`,
		`CREATE TRIGGER IF NOT EXISTS effect_redecisions_no_update
			BEFORE UPDATE ON effect_redecisions
			BEGIN SELECT RAISE(ABORT, 'effect redecisions are append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS effect_redecisions_no_delete
			BEFORE DELETE ON effect_redecisions
			BEGIN SELECT RAISE(ABORT, 'effect redecisions are append-only'); END`,
		// Review loop (Task 8): one round per submitted result,
		// assignments are the quorum seats. Metadata only — verdict
		// findings stay in the sealed verdict envelope in the queue,
		// never in this record or the audit detail. Rounds are
		// history like tasks: never retention-deleted.
		`CREATE TABLE IF NOT EXISTS review_rounds (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL,
			round INTEGER NOT NULL,
			result_envelope_id TEXT NOT NULL,
			executor TEXT NOT NULL,
			sensitivity TEXT NOT NULL,
			required INTEGER NOT NULL,
			state TEXT NOT NULL,
			decision TEXT NOT NULL DEFAULT '',
			decided_by TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			closed_at INTEGER,
			UNIQUE (task_id, round))`,
		`CREATE INDEX IF NOT EXISTS review_rounds_task
			ON review_rounds (task_id, round)`,
		`CREATE TABLE IF NOT EXISTS review_assignments (
			round_id INTEGER NOT NULL,
			reviewer TEXT NOT NULL,
			requested_at INTEGER NOT NULL,
			verdict TEXT NOT NULL DEFAULT '',
			verdict_envelope_id TEXT NOT NULL DEFAULT '',
			verdict_at INTEGER,
			PRIMARY KEY (round_id, reviewer))`,
		`CREATE TRIGGER IF NOT EXISTS review_rounds_no_delete
			BEFORE DELETE ON review_rounds
			BEGIN SELECT RAISE(ABORT, 'review record is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS review_assignments_no_delete
			BEFORE DELETE ON review_assignments
			BEGIN SELECT RAISE(ABORT, 'review record is append-only'); END`,
		// Owner gates (Task 9): approval requests for sensitive
		// work (task execution, role change, invite, retention
		// deletion) and the override event log (direct reports
		// and relayed claims). Append-only history like tasks:
		// decisions update state, rows are never deleted, and
		// retention never touches them.
		`CREATE TABLE IF NOT EXISTS owner_approvals (
			id TEXT PRIMARY KEY,
			kind TEXT NOT NULL,
			subject TEXT NOT NULL,
			task_id TEXT NOT NULL DEFAULT '',
			action_key TEXT NOT NULL DEFAULT '',
			categories TEXT NOT NULL DEFAULT '[]',
			detail TEXT NOT NULL DEFAULT '',
			requested_by TEXT NOT NULL,
			state TEXT NOT NULL,
			decided_by TEXT NOT NULL DEFAULT '',
			decision_reason TEXT NOT NULL DEFAULT '',
			decision_source TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			decided_at INTEGER,
			consumed_at INTEGER)`,
		`CREATE INDEX IF NOT EXISTS owner_approvals_state
			ON owner_approvals (state, created_at)`,
		`CREATE INDEX IF NOT EXISTS owner_approvals_task
			ON owner_approvals (task_id, created_at)`,
		`CREATE TRIGGER IF NOT EXISTS owner_approvals_no_delete
			BEFORE DELETE ON owner_approvals
			BEGIN SELECT RAISE(ABORT, 'owner approval record is append-only'); END`,
		`CREATE TABLE IF NOT EXISTS override_events (
			id TEXT PRIMARY KEY,
			task_id TEXT NOT NULL DEFAULT '',
			member TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL,
			action TEXT NOT NULL,
			detail TEXT NOT NULL DEFAULT '',
			narrowed_scope TEXT NOT NULL DEFAULT '',
			envelope_id TEXT NOT NULL DEFAULT '',
			actor TEXT NOT NULL,
			outcome TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS override_events_task
			ON override_events (task_id, created_at)`,
		`CREATE TRIGGER IF NOT EXISTS override_events_no_delete
			BEFORE DELETE ON override_events
			BEGIN SELECT RAISE(ABORT, 'override event log is append-only'); END`,
		// Artifacts (Task 10): the maestro is the canonical home.
		// Every submitted version is kept (pending, complete,
		// conflict, accepted, rejected, reference); the canonical
		// pointer moves only on explicit accept. Content rests
		// here once assembled and hash-verified; chunks are the
		// in-flight assembly buffer and are deleted on completion.
		// Version rows are history: never retention-deleted.
		`CREATE TABLE IF NOT EXISTS artifacts (
			artifact_id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			canonical_version INTEGER NOT NULL DEFAULT 0,
			created_by TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS artifact_versions (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			base_version INTEGER NOT NULL,
			mode TEXT NOT NULL,
			size INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			chunk_count INTEGER NOT NULL,
			state TEXT NOT NULL,
			conflict INTEGER NOT NULL DEFAULT 0,
			submitted_by TEXT NOT NULL,
			task_id TEXT NOT NULL DEFAULT '',
			reference TEXT NOT NULL DEFAULT '',
			content BLOB,
			created_at INTEGER NOT NULL,
			completed_at INTEGER,
			decided_by TEXT NOT NULL DEFAULT '',
			decision_reason TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (artifact_id, version))`,
		`CREATE TABLE IF NOT EXISTS artifact_chunks (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			idx INTEGER NOT NULL,
			sha256 TEXT NOT NULL,
			data BLOB NOT NULL,
			PRIMARY KEY (artifact_id, version, idx))`,
		`CREATE TRIGGER IF NOT EXISTS artifact_versions_no_delete
			BEFORE DELETE ON artifact_versions
			BEGIN SELECT RAISE(ABORT, 'artifact version history is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS artifacts_no_delete
			BEFORE DELETE ON artifacts
			BEGIN SELECT RAISE(ABORT, 'artifact registry is append-only'); END`,
		// Projects (Task 11): a durable DAG of steps. The step spec
		// (brief, assignee/candidates, dependencies) rests here so
		// resume after a maestro crash needs no one's memory; a
		// step's lifecycle task is created only when every
		// dependency is review-accepted, in the same transaction
		// that marks the step started. Checkpoints are the
		// append-only progress record. History like tasks: never
		// retention-deleted.
		`CREATE TABLE IF NOT EXISTS projects (
			project_id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			goal TEXT NOT NULL,
			state TEXT NOT NULL,
			spec_hash TEXT NOT NULL,
			created_by TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			completed_at INTEGER,
			cancelled_reason TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS project_steps (
			project_id TEXT NOT NULL,
			step_id TEXT NOT NULL,
			position INTEGER NOT NULL,
			title TEXT NOT NULL,
			member TEXT NOT NULL DEFAULT '',
			candidates TEXT NOT NULL DEFAULT '[]',
			assign_payload BLOB NOT NULL,
			task_id TEXT NOT NULL UNIQUE,
			state TEXT NOT NULL,
			started_at INTEGER,
			accepted_at INTEGER,
			PRIMARY KEY (project_id, step_id))`,
		`CREATE TABLE IF NOT EXISTS project_step_deps (
			project_id TEXT NOT NULL,
			step_id TEXT NOT NULL,
			depends_on_step_id TEXT NOT NULL,
			PRIMARY KEY (project_id, step_id, depends_on_step_id))`,
		`CREATE TABLE IF NOT EXISTS project_checkpoints (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id TEXT NOT NULL,
			seq INTEGER NOT NULL,
			kind TEXT NOT NULL,
			step_id TEXT NOT NULL DEFAULT '',
			accepted_count INTEGER NOT NULL,
			total_count INTEGER NOT NULL,
			detail TEXT NOT NULL DEFAULT '',
			actor TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			UNIQUE (project_id, seq))`,
		`CREATE INDEX IF NOT EXISTS project_checkpoints_project
			ON project_checkpoints (project_id, seq)`,
		`CREATE TRIGGER IF NOT EXISTS projects_no_delete
			BEFORE DELETE ON projects
			BEGIN SELECT RAISE(ABORT, 'project record is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS project_steps_no_delete
			BEFORE DELETE ON project_steps
			BEGIN SELECT RAISE(ABORT, 'project step record is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS project_step_deps_no_delete
			BEFORE DELETE ON project_step_deps
			BEGIN SELECT RAISE(ABORT, 'project dependency record is append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS project_checkpoints_no_update
			BEFORE UPDATE ON project_checkpoints
			BEGIN SELECT RAISE(ABORT, 'project checkpoints are append-only'); END`,
		`CREATE TRIGGER IF NOT EXISTS project_checkpoints_no_delete
			BEFORE DELETE ON project_checkpoints
			BEGIN SELECT RAISE(ABORT, 'project checkpoints are append-only'); END`,
		// Evidence lifecycle (ADR-0013): one row per task that has
		// entered the retention path — when the owner was warned,
		// the earliest deletion date that warning promised, an
		// optional owner hold, and the purge stamp/digest/reason.
		// Metadata only; rows are never deleted (the record that
		// deletion happened under policy/approval).
		`CREATE TABLE IF NOT EXISTS evidence_lifecycle (
			task_id TEXT PRIMARY KEY,
			warned_at INTEGER,
			warned_delete_after INTEGER,
			held_at INTEGER,
			held_by TEXT NOT NULL DEFAULT '',
			hold_reason TEXT NOT NULL DEFAULT '',
			purged_at INTEGER,
			purge_reason TEXT NOT NULL DEFAULT '',
			purge_digest TEXT NOT NULL DEFAULT '',
			purge_approval_id TEXT NOT NULL DEFAULT '')`,
		// Member deletion orders (ADR-0013): one row per
		// (task, member) the maestro ordered to delete local
		// evidence copies, with the signed ack's counts when it
		// lands. Blocked states (stale skill, revoked) stay
		// visible until they resolve; nothing here is content.
		`CREATE TABLE IF NOT EXISTS evidence_deletion_orders (
			task_id TEXT NOT NULL,
			member TEXT NOT NULL,
			state TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			order_envelope_id TEXT NOT NULL DEFAULT '',
			attempts INTEGER NOT NULL DEFAULT 0,
			requested_at INTEGER NOT NULL,
			sent_at INTEGER,
			acked_at INTEGER,
			inbound_deleted INTEGER NOT NULL DEFAULT 0,
			outbound_deleted INTEGER NOT NULL DEFAULT 0,
			artifact_files_deleted INTEGER NOT NULL DEFAULT 0,
			artifact_records_deleted INTEGER NOT NULL DEFAULT 0,
			detail TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (task_id, member))`,
		`CREATE INDEX IF NOT EXISTS evidence_deletion_orders_state
			ON evidence_deletion_orders (state, requested_at)`,
	}
	for _, stmt := range statements {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	// Schema v13 (ADR-0012): existing databases carry the
	// unconditional no-update triggers; CREATE IF NOT EXISTS above
	// cannot replace them. Swap any trigger whose definition does
	// not yet mention the retention guard for the guard-gated
	// form, so evidence purge can redact detail inside its
	// transaction and updates still abort everywhere else.
	for _, trig := range []struct{ name, ddl string }{
		{"false_commits_no_update", `CREATE TRIGGER false_commits_no_update
			BEFORE UPDATE ON false_commits
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'false-commit log is append-only'); END`},
		{"effects_no_update", `CREATE TRIGGER effects_no_update
			BEFORE UPDATE ON effects
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effects log is append-only'); END`},
		{"effect_confirmations_no_update", `CREATE TRIGGER effect_confirmations_no_update
			BEFORE UPDATE ON effect_confirmations
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effect confirmations are append-only'); END`},
		{"effect_owner_decisions_no_update", `CREATE TRIGGER effect_owner_decisions_no_update
			BEFORE UPDATE ON effect_owner_decisions
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effect owner decisions are append-only'); END`},
		{"effect_freezes_no_update", `CREATE TRIGGER effect_freezes_no_update
			BEFORE UPDATE ON effect_freezes
			WHEN NOT EXISTS (SELECT 1 FROM retention_guard WHERE id = 1 AND active = 1)
			BEGIN SELECT RAISE(ABORT, 'effect freeze log is append-only'); END`},
	} {
		var def string
		err := s.db.QueryRow(
			`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`,
			trig.name).Scan(&def)
		if err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
		if strings.Contains(def, "retention_guard") {
			continue
		}
		// Swap in one transaction: a crash never leaves the log
		// without its no-update trigger.
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
		if _, err := tx.Exec(`DROP TRIGGER ` + trig.name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migrate: %w", err)
		}
		if _, err := tx.Exec(trig.ddl); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migrate: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	// Column additions for existing tasks tables: CREATE TABLE IF
	// NOT EXISTS does not add columns to a table that already
	// exists (v3 -> v4 repair_rounds, v4 -> v5 owner gates).
	// Presence stamps for existing members tables (v7 -> v8).
	for _, col := range []struct{ name, ddl string }{
		{"last_announce_at", `ALTER TABLE members ADD COLUMN last_announce_at INTEGER`},
		{"last_heartbeat_at", `ALTER TABLE members ADD COLUMN last_heartbeat_at INTEGER`},
	} {
		if err := s.addColumnIfMissing("members", col.name, col.ddl); err != nil {
			return err
		}
	}
	for _, col := range []struct{ name, ddl string }{
		{"repair_rounds", `ALTER TABLE tasks ADD COLUMN repair_rounds INTEGER NOT NULL DEFAULT 0`},
		{"classification_reason", `ALTER TABLE tasks ADD COLUMN classification_reason TEXT NOT NULL DEFAULT ''`},
		{"sensitive_actions", `ALTER TABLE tasks ADD COLUMN sensitive_actions TEXT NOT NULL DEFAULT '[]'`},
		{"owner_approval_state", `ALTER TABLE tasks ADD COLUMN owner_approval_state TEXT NOT NULL DEFAULT 'not_required'`},
		{"owner_approval_id", `ALTER TABLE tasks ADD COLUMN owner_approval_id TEXT NOT NULL DEFAULT ''`},
		{"paused_from", `ALTER TABLE tasks ADD COLUMN paused_from TEXT NOT NULL DEFAULT ''`},
		{"pause_source", `ALTER TABLE tasks ADD COLUMN pause_source TEXT NOT NULL DEFAULT ''`},
		{"pause_reason", `ALTER TABLE tasks ADD COLUMN pause_reason TEXT NOT NULL DEFAULT ''`},
		{"narrowed_scope", `ALTER TABLE tasks ADD COLUMN narrowed_scope TEXT NOT NULL DEFAULT ''`},
		{"plan_revision", `ALTER TABLE tasks ADD COLUMN plan_revision INTEGER NOT NULL DEFAULT 1`},
		{"closed_at", `ALTER TABLE tasks ADD COLUMN closed_at INTEGER`},
	} {
		if err := s.addColumnIfMissing("tasks", col.name, col.ddl); err != nil {
			return err
		}
	}
	for _, col := range []struct{ name, ddl string }{
		{"instant", `ALTER TABLE invites ADD COLUMN instant INTEGER NOT NULL DEFAULT 0`},
		{"expected_fingerprint", `ALTER TABLE invites ADD COLUMN expected_fingerprint TEXT NOT NULL DEFAULT ''`},
	} {
		if err := s.addColumnIfMissing("invites", col.name, col.ddl); err != nil {
			return err
		}
	}
	// v14 backfill: a task already in a purgeable terminal state
	// closed no later than its last update. updated_at is the
	// best surviving stamp; the ADR-0013 warning grace (warn
	// first, delete no earlier than the warned date) means a
	// backfilled old task is never deleted without warning.
	if _, err := s.db.Exec(
		`UPDATE tasks SET closed_at = updated_at
		 WHERE closed_at IS NULL
		   AND state IN ('accepted', 'cancelled', 'outcome_resolved')`); err != nil {
		return fmt.Errorf("store: migrate closed_at: %w", err)
	}
	if err := s.migrateOwnerGates(); err != nil {
		return err
	}
	var version int
	err := s.db.QueryRow(`SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'schema_version'`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.db.Exec(`INSERT INTO meta (key, value) VALUES ('schema_version', ?)`,
			fmt.Sprint(schemaVersion)); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("store: schema version %d, this build speaks %d", version, schemaVersion)
	}
	if version < schemaVersion {
		// The idempotent DDL above already applied the newer
		// tables/triggers; stamp the migrated version.
		if _, err := s.db.Exec(`UPDATE meta SET value = ? WHERE key = 'schema_version'`,
			fmt.Sprint(schemaVersion)); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	return nil
}

// addColumnIfMissing applies one ALTER TABLE column addition when
// the column is absent (older schema), and is a no-op otherwise.
func (s *Store) addColumnIfMissing(table, column, ddl string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	found := false
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("store: migrate: %w", err)
		}
		if name == column {
			found = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	if found {
		return nil
	}
	if _, err := s.db.Exec(ddl); err != nil {
		return fmt.Errorf("store: migrate: %w", err)
	}
	return nil
}

// withTx runs fn in one immediate transaction under the store mutex.
// fn may return a sentinel-wrapped error after writing an audit
// entry for a rejection: callers that need the audit committed
// despite the error use commitThenError below.
func (s *Store) withTx(fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.withTxLocked(fn)
}

func (s *Store) withTxLocked(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// rejection carries an error whose audit entry must still commit:
// a refused message/invite/fingerprint is itself an auditable event,
// so the transaction commits and only then is the error returned.
type rejection struct{ err error }

func (r *rejection) Error() string { return r.err.Error() }
func (r *rejection) Unwrap() error { return r.err }

// withTxAudited is withTx for operations that audit their own
// rejection: fn returns *rejection to commit-then-fail, any other
// error rolls back.
func (s *Store) withTxAudited(fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		var rej *rejection
		if errors.As(err, &rej) {
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
			return rej.err
		}
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func requireNow(now time.Time) error {
	if now.IsZero() {
		return errors.New("store: timestamp is required")
	}
	return nil
}

func nanos(t time.Time) int64 { return t.UTC().UnixNano() }

func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

func nullNanos(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := fromNanos(n.Int64)
	return &t
}

// --- Audit log ---

// AuditEntry is one append-only audit record. Detail is JSON with
// event metadata only — never payloads, secrets, or private keys.
type AuditEntry struct {
	Seq      int64
	At       time.Time
	Actor    string
	Kind     string
	Subject  string
	Detail   string
	PrevHash []byte
	Hash     []byte
}

// Anchor is the audit chain head at a point in time, meant to be
// copied outside the maestro (owner chat) so later tampering with
// the whole chain is detectable against it (ADR-0006).
type Anchor struct {
	Seq  int64     `json:"seq"`
	Hash string    `json:"hash"` // hex SHA-256
	At   time.Time `json:"at"`
}

var genesisHash = make([]byte, sha256.Size)

func auditHash(seq, at int64, actor, kind, subject, detail string, prevHash []byte) []byte {
	h := sha256.New()
	h.Write([]byte("muse-maestro-bridge/audit/v1\n"))
	writeField := func(b []byte) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(b)))
		h.Write(lenBuf[:])
		h.Write(b)
	}
	var numBuf [8]byte
	binary.BigEndian.PutUint64(numBuf[:], uint64(seq))
	writeField(numBuf[:])
	binary.BigEndian.PutUint64(numBuf[:], uint64(at))
	writeField(numBuf[:])
	writeField([]byte(actor))
	writeField([]byte(kind))
	writeField([]byte(subject))
	writeField([]byte(detail))
	writeField(prevHash)
	return h.Sum(nil)
}

// secretDetailKey matches JSON keys that look like secret material
// ("invite_secret", "auth_token", "private_key", ...). Audit
// details are metadata; a secret-looking key means a caller bug.
var secretDetailKey = regexp.MustCompile(`(?i)"[^"]*(secret|token|password|private)[^"]*"\s*:`)

func encodeDetail(detail any) (string, error) {
	if detail == nil {
		return "{}", nil
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return "", fmt.Errorf("store: encode audit detail: %w", err)
	}
	if len(raw) > 4096 {
		return "", fmt.Errorf("store: audit detail %d bytes exceeds 4096", len(raw))
	}
	if key := secretDetailKey.Find(raw); key != nil {
		return "", fmt.Errorf("store: audit detail carries secret-looking key %s; secrets never enter the audit log", key)
	}
	return string(raw), nil
}

func validAuditField(name, value string, max int) error {
	if value == "" || len(value) > max {
		return fmt.Errorf("store: audit %s must be 1..%d bytes", name, max)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("store: audit %s carries control characters", name)
		}
	}
	return nil
}

// appendAuditTx appends one entry inside tx and returns it. The
// caller holds the store mutex (via withTx), so seq allocation and
// the hash chain are race-free.
func appendAuditTx(tx *sql.Tx, actor, kind, subject string, detail any, now time.Time) (AuditEntry, error) {
	if err := validAuditField("actor", actor, 128); err != nil {
		return AuditEntry{}, err
	}
	if err := validAuditField("kind", kind, 64); err != nil {
		return AuditEntry{}, err
	}
	if err := validAuditField("subject", subject, 256); err != nil {
		return AuditEntry{}, err
	}
	if err := requireNow(now); err != nil {
		return AuditEntry{}, err
	}
	detailJSON, err := encodeDetail(detail)
	if err != nil {
		return AuditEntry{}, err
	}
	var lastSeq int64
	var lastHash []byte
	err = tx.QueryRow(`SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &lastHash)
	if errors.Is(err, sql.ErrNoRows) {
		// Empty log: continue from the latest retention checkpoint,
		// or genesis when nothing was ever deleted.
		err = tx.QueryRow(`SELECT seq, hash FROM audit_checkpoints ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &lastHash)
		if errors.Is(err, sql.ErrNoRows) {
			lastSeq, lastHash = 0, genesisHash
		} else if err != nil {
			return AuditEntry{}, err
		}
	} else if err != nil {
		return AuditEntry{}, err
	}
	entry := AuditEntry{
		Seq: lastSeq + 1, At: now.UTC(), Actor: actor, Kind: kind,
		Subject: subject, Detail: detailJSON, PrevHash: lastHash,
	}
	entry.Hash = auditHash(entry.Seq, nanos(entry.At), actor, kind, subject, detailJSON, lastHash)
	if _, err := tx.Exec(
		`INSERT INTO audit (seq, at, actor, kind, subject, detail, prev_hash, hash)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.Seq, nanos(entry.At), actor, kind, subject, detailJSON, entry.PrevHash, entry.Hash,
	); err != nil {
		return AuditEntry{}, err
	}
	return entry, nil
}

// AppendAudit appends one audit entry. Every message, decision, role
// change, and override goes through here or the audited operations
// below; detail must be metadata, never secret material.
func (s *Store) AppendAudit(actor, kind, subject string, detail any, now time.Time) (AuditEntry, error) {
	var entry AuditEntry
	err := s.withTx(func(tx *sql.Tx) error {
		var err error
		entry, err = appendAuditTx(tx, actor, kind, subject, detail, now)
		return err
	})
	return entry, err
}

// AuditEntries returns entries after afterSeq, oldest first.
func (s *Store) AuditEntries(afterSeq int64, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT seq, at, actor, kind, subject, detail, prev_hash, hash
		 FROM audit WHERE seq > ? ORDER BY seq LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var at int64
		if err := rows.Scan(&e.Seq, &at, &e.Actor, &e.Kind, &e.Subject, &e.Detail, &e.PrevHash, &e.Hash); err != nil {
			return nil, err
		}
		e.At = fromNanos(at)
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// AuditHead returns the current chain head as an Anchor (genesis
// seq 0 when the log is empty and nothing was retained away).
func (s *Store) AuditHead() (Anchor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.auditHeadLocked()
}

func (s *Store) auditHeadLocked() (Anchor, error) {
	var seq, at int64
	var hash []byte
	err := s.db.QueryRow(`SELECT seq, at, hash FROM audit ORDER BY seq DESC LIMIT 1`).Scan(&seq, &at, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = s.db.QueryRow(`SELECT seq, created_at, hash FROM audit_checkpoints ORDER BY seq DESC LIMIT 1`).Scan(&seq, &at, &hash)
		if errors.Is(err, sql.ErrNoRows) {
			return Anchor{Seq: 0, Hash: hex.EncodeToString(genesisHash)}, nil
		}
	}
	if err != nil {
		return Anchor{}, err
	}
	return Anchor{Seq: seq, Hash: hex.EncodeToString(hash), At: fromNanos(at)}, nil
}

// chainStart returns the (seq, hash) verification starts from: the
// latest retention checkpoint, or genesis.
func (s *Store) chainStartLocked() (int64, []byte, error) {
	var seq int64
	var hash []byte
	err := s.db.QueryRow(`SELECT seq, hash FROM audit_checkpoints ORDER BY seq DESC LIMIT 1`).Scan(&seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, genesisHash, nil
	}
	if err != nil {
		return 0, nil, err
	}
	return seq, hash, nil
}

// verifyChainLocked recomputes the chain from the latest checkpoint
// (or genesis) through uptoSeq (0 = head), returning the hash at
// uptoSeq. Any gap, broken link, or edited row is an error.
func (s *Store) verifyChainLocked(uptoSeq int64) ([]byte, error) {
	// Checkpoint linkage: each checkpoint names the previous one.
	rows, err := s.db.Query(
		`SELECT seq, hash, prev_checkpoint_seq, prev_checkpoint_hash
		 FROM audit_checkpoints ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	prevSeq, prevHash := int64(0), genesisHash
	for rows.Next() {
		var seq, prevCpSeq int64
		var hash, prevCpHash []byte
		if err := rows.Scan(&seq, &hash, &prevCpSeq, &prevCpHash); err != nil {
			rows.Close()
			return nil, err
		}
		if prevCpSeq != prevSeq || hex.EncodeToString(prevCpHash) != hex.EncodeToString(prevHash) {
			rows.Close()
			return nil, fmt.Errorf("store: audit checkpoint at seq %d does not link to previous checkpoint %d", seq, prevSeq)
		}
		if len(hash) != sha256.Size {
			rows.Close()
			return nil, fmt.Errorf("store: audit checkpoint at seq %d has malformed hash", seq)
		}
		prevSeq, prevHash = seq, hash
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	startSeq, startHash, err := s.chainStartLocked()
	if err != nil {
		return nil, err
	}
	if uptoSeq != 0 && uptoSeq < startSeq {
		return nil, fmt.Errorf("store: seq %d predates retention checkpoint %d and can no longer be verified", uptoSeq, startSeq)
	}
	if uptoSeq == startSeq && uptoSeq != 0 {
		return startHash, nil
	}
	query := `SELECT seq, at, actor, kind, subject, detail, prev_hash, hash
		FROM audit WHERE seq > ?`
	args := []any{startSeq}
	if uptoSeq != 0 {
		query += ` AND seq <= ?`
		args = append(args, uptoSeq)
	}
	query += ` ORDER BY seq`
	rows, err = s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	expectSeq, expectPrev := startSeq+1, startHash
	var lastHash []byte
	for rows.Next() {
		var seq, at int64
		var actor, kind, subject, detail string
		var prevHash, hash []byte
		if err := rows.Scan(&seq, &at, &actor, &kind, &subject, &detail, &prevHash, &hash); err != nil {
			return nil, err
		}
		if seq != expectSeq {
			return nil, fmt.Errorf("store: audit gap: want seq %d, found %d", expectSeq, seq)
		}
		if hex.EncodeToString(prevHash) != hex.EncodeToString(expectPrev) {
			return nil, fmt.Errorf("store: audit chain broken at seq %d", seq)
		}
		if hex.EncodeToString(auditHash(seq, at, actor, kind, subject, detail, prevHash)) != hex.EncodeToString(hash) {
			return nil, fmt.Errorf("store: audit entry %d hash mismatch: entry was edited", seq)
		}
		expectSeq++
		expectPrev = hash
		lastHash = hash
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if uptoSeq != 0 && expectSeq != uptoSeq+1 {
		return nil, fmt.Errorf("store: audit head is before seq %d", uptoSeq)
	}
	if lastHash == nil {
		return startHash, nil
	}
	return lastHash, nil
}

// VerifyAudit recomputes the whole surviving hash chain.
func (s *Store) VerifyAudit() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.verifyChainLocked(0)
	return err
}

// VerifyAnchor checks an externally held anchor against the chain:
// the entry at anchor.Seq must hash to anchor.Hash, with every link
// from the last checkpoint to it intact. An anchor older than the
// retention checkpoint verifies only if a checkpoint sits exactly
// at its seq.
func (s *Store) VerifyAnchor(anchor Anchor) error {
	want, err := hex.DecodeString(anchor.Hash)
	if err != nil || len(want) != sha256.Size {
		return fmt.Errorf("store: malformed anchor hash %q", anchor.Hash)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if anchor.Seq == 0 {
		if hex.EncodeToString(want) != hex.EncodeToString(genesisHash) {
			return errors.New("store: genesis anchor hash mismatch")
		}
		return nil
	}
	// Exact checkpoint match verifies even after retention.
	var cpHash []byte
	err = s.db.QueryRow(`SELECT hash FROM audit_checkpoints WHERE seq = ?`, anchor.Seq).Scan(&cpHash)
	if err == nil {
		if hex.EncodeToString(cpHash) != hex.EncodeToString(want) {
			return fmt.Errorf("store: anchor at seq %d does not match retention checkpoint", anchor.Seq)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	got, err := s.verifyChainLocked(anchor.Seq)
	if err != nil {
		return err
	}
	if hex.EncodeToString(got) != hex.EncodeToString(want) {
		return fmt.Errorf("store: anchor mismatch at seq %d: chain was rewritten or anchor is foreign", anchor.Seq)
	}
	return nil
}

// RecordAnchorExport records that the current head was exported
// outside the maestro (owner chat) and audits the export. The
// anchor itself is not secret; its value is being held elsewhere.
func (s *Store) RecordAnchorExport(anchor Anchor, actor string, now time.Time) error {
	return s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO meta (key, value) VALUES ('last_anchor', ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			fmt.Sprintf("%d:%s:%d", anchor.Seq, anchor.Hash, nanos(now))); err != nil {
			return err
		}
		_, err := appendAuditTx(tx, actor, "audit.anchored", "audit",
			map[string]any{"seq": anchor.Seq, "hash": anchor.Hash}, now)
		return err
	})
}

// LastAnchorExport returns the last exported anchor and when, if any.
func (s *Store) LastAnchorExport() (Anchor, time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var value string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'last_anchor'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return Anchor{}, time.Time{}, false, nil
	}
	if err != nil {
		return Anchor{}, time.Time{}, false, err
	}
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return Anchor{}, time.Time{}, false, fmt.Errorf("store: malformed last_anchor %q", value)
	}
	var seq, at int64
	if _, err := fmt.Sscan(parts[0], &seq); err != nil {
		return Anchor{}, time.Time{}, false, err
	}
	if _, err := fmt.Sscan(parts[2], &at); err != nil {
		return Anchor{}, time.Time{}, false, err
	}
	return Anchor{Seq: seq, Hash: parts[1]}, fromNanos(at), true, nil
}

// --- Alerts ---

// Alert is a persisted owner-facing alert (member absence, queue
// depth, backup failure, anchor due). The maestro agent surfaces
// unacknowledged alerts in the owner chat; the store keeps them so
// an alert raised while nobody watched is not lost.
type Alert struct {
	ID             int64
	Kind           string
	Member         string
	Detail         string
	CreatedAt      time.Time
	AcknowledgedAt *time.Time
}

// RaiseAlert persists an alert unless an unacknowledged alert of the
// same kind+member was raised within renotify (renotify 0 = any
// unacknowledged alert suppresses). Returns the alert and whether
// it was newly raised (callers notify the owner only then).
func (s *Store) RaiseAlert(kind, member, detail string, now time.Time, renotify time.Duration) (Alert, bool, error) {
	if err := requireNow(now); err != nil {
		return Alert{}, false, err
	}
	if len(detail) > 1024 {
		detail = detail[:1024]
	}
	var alert Alert
	raised := false
	err := s.withTx(func(tx *sql.Tx) error {
		var id, created int64
		var existingDetail string
		query := `SELECT id, detail, created_at FROM alerts
			WHERE kind = ? AND member = ? AND acknowledged_at IS NULL`
		args := []any{kind, member}
		if renotify > 0 {
			query += ` AND created_at > ?`
			args = append(args, nanos(now.Add(-renotify)))
		}
		query += ` ORDER BY id DESC LIMIT 1`
		err := tx.QueryRow(query, args...).Scan(&id, &existingDetail, &created)
		if err == nil {
			alert = Alert{ID: id, Kind: kind, Member: member, Detail: existingDetail, CreatedAt: fromNanos(created)}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		res, err := tx.Exec(
			`INSERT INTO alerts (kind, member, detail, created_at) VALUES (?, ?, ?, ?)`,
			kind, member, detail, nanos(now))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		if err != nil {
			return err
		}
		alert = Alert{ID: id, Kind: kind, Member: member, Detail: detail, CreatedAt: now.UTC()}
		raised = true
		subject := member
		if subject == "" {
			subject = kind
		}
		_, err = appendAuditTx(tx, "maestro", "alert.raised", subject,
			map[string]any{"alert_kind": kind, "detail": detail}, now)
		return err
	})
	return alert, raised, err
}

// ListAlerts returns alerts oldest first, optionally only
// unacknowledged ones.
func (s *Store) ListAlerts(unackedOnly bool) ([]Alert, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query := `SELECT id, kind, member, detail, created_at, acknowledged_at FROM alerts`
	if unackedOnly {
		query += ` WHERE acknowledged_at IS NULL`
	}
	query += ` ORDER BY id`
	rows, err := s.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var alerts []Alert
	for rows.Next() {
		var a Alert
		var created int64
		var acked sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Kind, &a.Member, &a.Detail, &created, &acked); err != nil {
			return nil, err
		}
		a.CreatedAt = fromNanos(created)
		a.AcknowledgedAt = nullNanos(acked)
		alerts = append(alerts, a)
	}
	return alerts, rows.Err()
}

// AckAlert acknowledges one alert (owner/maestro saw it).
func (s *Store) AckAlert(id int64, actor string, now time.Time) error {
	return s.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE alerts SET acknowledged_at = ? WHERE id = ? AND acknowledged_at IS NULL`,
			nanos(now), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("store: alert %d not found or already acknowledged", id)
		}
		_, err = appendAuditTx(tx, actor, "alert.acknowledged", fmt.Sprint(id), nil, now)
		return err
	})
}

// ClearAlerts auto-acknowledges open alerts of a kind+member when
// the condition resolved (member seen again, queue drained).
func (s *Store) ClearAlerts(kind, member string, now time.Time) (int, error) {
	cleared := 0
	err := s.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE alerts SET acknowledged_at = ?
			 WHERE kind = ? AND member = ? AND acknowledged_at IS NULL`,
			nanos(now), kind, member)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		cleared = int(n)
		if cleared == 0 {
			return nil
		}
		subject := member
		if subject == "" {
			subject = kind
		}
		_, err = appendAuditTx(tx, "maestro", "alert.cleared", subject,
			map[string]any{"alert_kind": kind, "count": cleared}, now)
		return err
	})
	return cleared, err
}
