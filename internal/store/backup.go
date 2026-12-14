package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// BackupManifest describes one backup file: when, schema, content
// hash, audit anchor at backup time, and row counts. Restore
// verifies all of it before the restored store is trusted. The
// backup carries the audit log's sensitivity, so backup and
// manifest are 0600 like the live database (ADR-0006).
type BackupManifest struct {
	CreatedAt     time.Time `json:"created_at"`
	SchemaVersion int       `json:"schema_version"`
	DBFile        string    `json:"db_file"`
	SHA256        string    `json:"sha256"`
	AuditAnchor   Anchor    `json:"audit_anchor"`
	Members       int       `json:"members"`
	QueuePending  int       `json:"queue_pending"`
	AuditEntries  int       `json:"audit_entries"`
	Traces        int       `json:"traces,omitempty"`
	Tasks         int       `json:"tasks,omitempty"`
	Reviews       int       `json:"reviews,omitempty"`
	Approvals     int       `json:"approvals,omitempty"`
	Overrides     int       `json:"overrides,omitempty"`
	Artifacts     int       `json:"artifacts,omitempty"`
	Projects      int       `json:"projects,omitempty"`
}

func (s *Store) countsLocked() (members, pending, auditEntries, traces, tasks, reviews, approvals, overrides, artifacts, projects int, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*) FROM members`).Scan(&members)
	if err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM queue WHERE acked_at IS NULL`).Scan(&pending)
	if err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM audit`).Scan(&auditEntries)
	if err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM traces`).Scan(&traces)
	if err != nil {
		return
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM tasks`).Scan(&tasks); err != nil {
		return
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM review_rounds`).Scan(&reviews); err != nil {
		return
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM owner_approvals`).Scan(&approvals); err != nil {
		return
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM override_events`).Scan(&overrides); err != nil {
		return
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM artifact_versions`).Scan(&artifacts); err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM projects`).Scan(&projects)
	return
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// Backup writes a consistent snapshot (VACUUM INTO) to destPath,
// which must not exist, plus a manifest beside it. Both files are
// 0600 (the snapshot is chmodded right after VACUUM creates it; the
// containing directory is created 0700) and both are fsynced with
// the error checked; the directory sync is best-effort. The backup
// is audited in the live log; the manifest anchor is the chain head
// the snapshot contains.
func (s *Store) Backup(destPath string, now time.Time) (BackupManifest, error) {
	if err := requireNow(now); err != nil {
		return BackupManifest{}, err
	}
	if _, err := os.Stat(destPath); err == nil {
		return BackupManifest{}, fmt.Errorf("store: backup destination %s already exists", destPath)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return BackupManifest{}, err
	}
	s.mu.Lock()
	anchor, err := s.auditHeadLocked()
	if err != nil {
		s.mu.Unlock()
		return BackupManifest{}, err
	}
	members, pending, auditEntries, traces, tasks, reviews, approvals, overrides, artifacts, projects, err := s.countsLocked()
	if err != nil {
		s.mu.Unlock()
		return BackupManifest{}, err
	}
	escaped := strings.ReplaceAll(destPath, "'", "''")
	if _, err := s.db.Exec(`VACUUM INTO '` + escaped + `'`); err != nil {
		s.mu.Unlock()
		return BackupManifest{}, fmt.Errorf("store: backup vacuum: %w", err)
	}
	s.mu.Unlock()

	cleanup := func(err error) (BackupManifest, error) {
		_ = os.Remove(destPath)
		_ = os.Remove(destPath + ".manifest.json")
		return BackupManifest{}, err
	}
	if err := os.Chmod(destPath, 0o600); err != nil {
		return cleanup(err)
	}
	// Fsync the snapshot itself, checked: a backup that only
	// reached the page cache is not a backup. (The directory sync
	// below stays best-effort; some filesystems refuse it.)
	bf, err := os.OpenFile(destPath, os.O_RDWR, 0)
	if err != nil {
		return cleanup(err)
	}
	if err := bf.Sync(); err != nil {
		bf.Close()
		return cleanup(err)
	}
	if err := bf.Close(); err != nil {
		return cleanup(err)
	}
	digest, err := hashFile(destPath)
	if err != nil {
		return cleanup(err)
	}
	manifest := BackupManifest{
		CreatedAt: now.UTC(), SchemaVersion: schemaVersion,
		DBFile: filepath.Base(destPath), SHA256: digest,
		AuditAnchor: anchor, Members: members,
		QueuePending: pending, AuditEntries: auditEntries, Traces: traces, Tasks: tasks, Reviews: reviews,
		Approvals: approvals, Overrides: overrides, Artifacts: artifacts, Projects: projects,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return cleanup(err)
	}
	manifestPath := destPath + ".manifest.json"
	f, err := os.OpenFile(manifestPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return cleanup(err)
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		f.Close()
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		return cleanup(err)
	}
	syncDir(filepath.Dir(destPath))
	if _, err := s.AppendAudit("maestro", "backup.created", manifest.DBFile,
		map[string]any{"sha256": digest, "anchor_seq": anchor.Seq,
			"members": members, "queue_pending": pending}, now); err != nil {
		return BackupManifest{}, fmt.Errorf("store: backup written but audit failed: %w", err)
	}
	return manifest, nil
}

// RestoreBackup verifies a backup against its manifest (content
// hash, schema, integrity, audit chain, anchor, counts) and
// installs it as maestro.db in destDir, which must not already hold
// a database. The restore itself is audited in the restored log.
// On any verification failure the copied file is removed so the
// directory stays clean for a retry.
func RestoreBackup(backupPath, destDir string) (BackupManifest, error) {
	raw, err := os.ReadFile(backupPath + ".manifest.json")
	if err != nil {
		return BackupManifest{}, fmt.Errorf("store: read backup manifest: %w", err)
	}
	var manifest BackupManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return BackupManifest{}, fmt.Errorf("store: parse backup manifest: %w", err)
	}
	if manifest.SchemaVersion < 1 || manifest.SchemaVersion > schemaVersion {
		return BackupManifest{}, fmt.Errorf("store: backup schema %d, this build speaks %d",
			manifest.SchemaVersion, schemaVersion)
	}
	// An older backup restores fine: Open migrates it to the
	// current schema (newer tables appear empty) before counts verify.
	digest, err := hashFile(backupPath)
	if err != nil {
		return BackupManifest{}, err
	}
	if digest != manifest.SHA256 {
		return BackupManifest{}, errors.New("store: backup file hash does not match manifest: file was altered or corrupted")
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return BackupManifest{}, err
	}
	destPath := filepath.Join(destDir, "maestro.db")
	if _, err := os.Stat(destPath); err == nil {
		return BackupManifest{}, fmt.Errorf("store: %s already exists; restore refuses to overwrite", destPath)
	}
	src, err := os.Open(backupPath)
	if err != nil {
		return BackupManifest{}, err
	}
	defer src.Close()
	dst, err := os.OpenFile(destPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return BackupManifest{}, err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		_ = os.Remove(destPath)
		return BackupManifest{}, err
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		_ = os.Remove(destPath)
		return BackupManifest{}, err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(destPath)
		return BackupManifest{}, err
	}
	syncDir(destDir)

	fail := func(err error) (BackupManifest, error) {
		_ = os.Remove(destPath)
		_ = os.Remove(destPath + "-wal")
		_ = os.Remove(destPath + "-shm")
		return BackupManifest{}, err
	}
	restored, err := Open(destPath)
	if err != nil {
		return fail(err)
	}
	defer restored.Close()
	var integrity string
	if err := restored.db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return fail(err)
	}
	if integrity != "ok" {
		return fail(fmt.Errorf("store: restored database integrity_check: %s", integrity))
	}
	if err := restored.VerifyAudit(); err != nil {
		return fail(fmt.Errorf("store: restored audit chain: %w", err))
	}
	if err := restored.VerifyAnchor(manifest.AuditAnchor); err != nil {
		return fail(fmt.Errorf("store: restored audit anchor: %w", err))
	}
	restored.mu.Lock()
	members, pending, auditEntries, traces, tasks, reviews, approvals, overrides, artifacts, projects, err := restored.countsLocked()
	restored.mu.Unlock()
	if err != nil {
		return fail(err)
	}
	if members != manifest.Members || pending != manifest.QueuePending ||
		auditEntries != manifest.AuditEntries ||
		(manifest.SchemaVersion >= 2 && traces != manifest.Traces) ||
		(manifest.SchemaVersion >= 3 && tasks != manifest.Tasks) ||
		(manifest.SchemaVersion >= 4 && reviews != manifest.Reviews) ||
		(manifest.SchemaVersion >= 5 && (approvals != manifest.Approvals || overrides != manifest.Overrides)) ||
		(manifest.SchemaVersion >= 6 && artifacts != manifest.Artifacts) ||
		(manifest.SchemaVersion >= 7 && projects != manifest.Projects) {
		return fail(fmt.Errorf(
			"store: restored counts members=%d pending=%d audit=%d traces=%d tasks=%d reviews=%d approvals=%d overrides=%d artifacts=%d projects=%d, manifest says %d/%d/%d/%d/%d/%d/%d/%d/%d/%d",
			members, pending, auditEntries, traces, tasks, reviews, approvals, overrides, artifacts, projects,
			manifest.Members, manifest.QueuePending, manifest.AuditEntries, manifest.Traces, manifest.Tasks, manifest.Reviews, manifest.Approvals, manifest.Overrides, manifest.Artifacts, manifest.Projects))
	}
	if _, err := restored.AppendAudit("owner", "backup.restored", manifest.DBFile,
		map[string]any{"sha256": manifest.SHA256, "anchor_seq": manifest.AuditAnchor.Seq},
		time.Now()); err != nil {
		return fail(err)
	}
	return manifest, nil
}

// RetentionPolicy bounds how long operational records live. Zero
// for a class means keep forever for that class. Task evidence
// content/mail/results are governed separately by EvidencePolicy
// (ADR-0013: finite by default, warned, owner-configurable);
// pending (unacknowledged) non-evidence queue mail is never
// deleted by this policy at any age.
type RetentionPolicy struct {
	AckedQueue time.Duration
	Dedup      time.Duration
	Invites    time.Duration
	Audit      time.Duration
	Traces     time.Duration
}

// DefaultRetentionPolicy is the default for the operational
// classes below (acked non-task queue mail, dedup, invites,
// audit prefix, traces): keep forever unless the owner configures
// a scheduled policy or approves a manual run. Task evidence is
// NOT in this policy: it has its own finite default with warning
// (EvidencePolicy, ADR-0013), which supersedes ADR-0012's
// keep-forever evidence default. Task/result/review/approval/
// override/effect/false-commit/artifact records (metadata and
// hashes) are never retention-deleted at any policy.
func DefaultRetentionPolicy() RetentionPolicy { return RetentionPolicy{} }

// IsZero reports whether the policy deletes nothing.
func (p RetentionPolicy) IsZero() bool { return p == RetentionPolicy{} }

// RetentionResult reports what one retention pass removed.
type RetentionResult struct {
	QueueDeleted   int
	DedupDeleted   int
	InvitesDeleted int
	AuditDeleted   int
	TracesDeleted  int
	Checkpoint     *Anchor
}

// ApplyRetention deletes only expired records under an
// owner-configured standing policy (scheduled retention). A
// manual retention run is irreversible deletion and passes the
// owner gate instead (RequestRetention/ExecuteRetentionApproval);
// the CLI uses that path. Tasks, owner approvals, and override
// events are never retention-deleted.
//
// It deletes only expired records: acked queue mail (never mail
// tied to a non-terminal task, never the accepted result
// envelope — ADR-0012), dedup keys, dead invites, and the audit
// prefix older than the
// audit cutoff. Audit deletion removes a contiguous prefix only,
// records a checkpoint (seq+hash of the last deleted entry) so the
// surviving chain still verifies and an external anchor at the
// checkpoint seq still matches, and audits the deletion itself in
// the same transaction (ADR-0006).
func (s *Store) ApplyRetention(policy RetentionPolicy, actor string, now time.Time) (RetentionResult, error) {
	if err := requireNow(now); err != nil {
		return RetentionResult{}, err
	}
	var result RetentionResult
	err := s.withTx(func(tx *sql.Tx) error {
		var err error
		result, err = applyRetentionTx(tx, policy, actor, now)
		return err
	})
	return result, err
}

func applyRetentionTx(tx *sql.Tx, policy RetentionPolicy, actor string, now time.Time) (RetentionResult, error) {
	var result RetentionResult
	err := func() error {
		deleteCount := func(query string, args ...any) (int, error) {
			res, err := tx.Exec(query, args...)
			if err != nil {
				return 0, err
			}
			n, _ := res.RowsAffected()
			return int(n), nil
		}
		var err error
		if policy.AckedQueue > 0 {
			// Evidence guard (ADR-0012): acked mail tied to a task
			// that is not purgeable-terminal is the working record
			// (the result under review lives only in its envelope),
			// and the accepted result envelope is the evidence of
			// record — retention never deletes either. The accepted
			// envelope leaves only through owner-approved evidence
			// purge.
			result.QueueDeleted, err = deleteCount(
				`DELETE FROM queue WHERE acked_at IS NOT NULL AND acked_at < ?
				 AND NOT EXISTS (
				   SELECT 1 FROM tasks t WHERE t.task_id = queue.task_id
				     AND (t.state NOT IN ('accepted', 'cancelled', 'outcome_resolved')
				          OR queue.envelope_id = t.accepted_result_envelope_id))`,
				nanos(now.Add(-policy.AckedQueue)))
			if err != nil {
				return err
			}
		}
		if policy.Dedup > 0 {
			result.DedupDeleted, err = deleteCount(
				`DELETE FROM dedup WHERE seen_at < ?`,
				nanos(now.Add(-policy.Dedup)))
			if err != nil {
				return err
			}
		}
		if policy.Invites > 0 {
			// Only dead invites: consumed, revoked, or expired —
			// and dead since before the cutoff. A live invite is
			// never deleted.
			result.InvitesDeleted, err = deleteCount(
				`DELETE FROM invites
				 WHERE (consumed_at IS NOT NULL OR revoked != 0 OR expires_at < ?)
				   AND COALESCE(consumed_at, expires_at) < ?`,
				nanos(now), nanos(now.Add(-policy.Invites)))
			if err != nil {
				return err
			}
		}
		if policy.Traces > 0 {
			// Traces are append-only; deletion runs inside the
			// retention guard, expired traces only.
			if _, err := tx.Exec(`UPDATE retention_guard SET active = 1 WHERE id = 1`); err != nil {
				return err
			}
			result.TracesDeleted, err = deleteCount(
				`DELETE FROM traces WHERE at < ?`, nanos(now.Add(-policy.Traces)))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE retention_guard SET active = 0 WHERE id = 1`); err != nil {
				return err
			}
		}
		if policy.Audit > 0 {
			cutoff := nanos(now.Add(-policy.Audit))
			// Contiguous prefix: everything before the first entry
			// at or after the cutoff.
			var firstKept sql.NullInt64
			if err := tx.QueryRow(
				`SELECT MIN(seq) FROM audit WHERE at >= ?`, cutoff).Scan(&firstKept); err != nil {
				return err
			}
			var lastDeletedSeq int64
			var lastDeletedHash []byte
			var lastDeletedAt int64
			query := `SELECT seq, hash, at FROM audit`
			var args []any
			if firstKept.Valid {
				query += ` WHERE seq < ?`
				args = append(args, firstKept.Int64)
			}
			query += ` ORDER BY seq DESC LIMIT 1`
			err := tx.QueryRow(query, args...).Scan(&lastDeletedSeq, &lastDeletedHash, &lastDeletedAt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if err == nil {
				// Link the new checkpoint to the previous one.
				prevSeq, prevHash := int64(0), genesisHash
				err := tx.QueryRow(
					`SELECT seq, hash FROM audit_checkpoints ORDER BY seq DESC LIMIT 1`).
					Scan(&prevSeq, &prevHash)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if _, err := tx.Exec(
					`INSERT INTO audit_checkpoints
						(seq, hash, prev_checkpoint_seq, prev_checkpoint_hash, created_at, reason)
					 VALUES (?, ?, ?, ?, ?, ?)`,
					lastDeletedSeq, lastDeletedHash, prevSeq, prevHash,
					nanos(now), "retention"); err != nil {
					return err
				}
				if _, err := tx.Exec(
					`UPDATE retention_guard SET active = 1 WHERE id = 1`); err != nil {
					return err
				}
				result.AuditDeleted, err = deleteCount(
					`DELETE FROM audit WHERE seq <= ?`, lastDeletedSeq)
				if err != nil {
					return err
				}
				if _, err := tx.Exec(
					`UPDATE retention_guard SET active = 0 WHERE id = 1`); err != nil {
					return err
				}
				result.Checkpoint = &Anchor{
					Seq:  lastDeletedSeq,
					Hash: hex.EncodeToString(lastDeletedHash),
					At:   fromNanos(lastDeletedAt),
				}
			}
		}
		if result.QueueDeleted+result.DedupDeleted+result.InvitesDeleted+result.AuditDeleted+result.TracesDeleted == 0 {
			return nil
		}
		detail := map[string]any{
			"queue_deleted": result.QueueDeleted, "dedup_deleted": result.DedupDeleted,
			"invites_deleted": result.InvitesDeleted, "audit_deleted": result.AuditDeleted,
			"traces_deleted": result.TracesDeleted,
		}
		if result.Checkpoint != nil {
			detail["checkpoint_seq"] = result.Checkpoint.Seq
			detail["checkpoint_hash"] = result.Checkpoint.Hash
		}
		_, err = appendAuditTx(tx, actor, "retention.applied", "store", detail, now)
		return err
	}()
	return result, err
}
