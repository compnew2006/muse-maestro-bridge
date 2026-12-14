package main

// Evidence CLI (ADR-0012): owner export and owner-approved
// evidence purge, on the maestro's local operator surface only.
// There is no member or MCP path to either: the export holds
// result/evidence content, and purge is irreversible deletion
// under a one-shot owner approval (the retention pattern).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"wakilmesh/internal/maestro"
)

// cmdEvidenceExport writes one task's evidence bundle for the
// owner: 0600, refuses to overwrite, intent audited before
// writing and completion audited with the bundle hash. If the
// completion audit fails the file is removed.
func (c *cliEnv) cmdEvidenceExport(args []string) error {
	fs := c.flags("evidence-export")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	taskID := fs.String("task", "", "task id")
	outPath := fs.String("out", "", "output file (created 0600, must not exist)")
	includeContent := fs.Bool("include-artifact-content", false,
		"embed artifact bytes (base64); default is hashes and sizes only")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *taskID == "" || *outPath == "" {
		return fmt.Errorf("--task and --out are required")
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	bundle, err := svc.ExportEvidence(*taskID, *includeContent)
	if err != nil {
		return err
	}
	// Audit the intent before any bytes land: a crash between
	// write and completion audit still leaves a record that an
	// export was started for this task and file.
	if _, err := st.AppendAudit("maestro", "evidence.export_started", *taskID,
		map[string]any{
			"file": filepath.Base(*outPath), "artifact_content": *includeContent,
		}, time.Now().UTC()); err != nil {
		return fmt.Errorf("evidence export refused: audit failed: %w", err)
	}
	raw, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(*outPath); dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(*outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("evidence export: %w", err)
	}
	cleanup := func(err error) error {
		f.Close()
		_ = os.Remove(*outPath)
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(*outPath)
		return err
	}
	digest := sha256.Sum256(raw)
	digestHex := hex.EncodeToString(digest[:])
	if _, err := st.AppendAudit("maestro", "evidence.exported", *taskID,
		map[string]any{
			"file": filepath.Base(*outPath), "sha256": digestHex,
			"bytes": len(raw), "artifact_content": *includeContent,
			"envelopes": len(bundle.Envelopes),
		}, time.Now().UTC()); err != nil {
		_ = os.Remove(*outPath)
		return fmt.Errorf("evidence export removed: audit failed: %w", err)
	}
	fmt.Fprintf(c.stdout, "exported task %s evidence to %s (sha256=%s bytes=%d envelopes=%d)\n",
		*taskID, *outPath, digestHex, len(raw), len(bundle.Envelopes))
	fmt.Fprintln(c.stderr, "the export holds evidence content at the audit log's sensitivity; keep it outside the maestro under the owner's control")
	return nil
}

// cmdEvidencePurge requests owner approval to purge one terminal
// task's evidence content; with --approval it executes exactly
// the approved purge once. Hashes and metadata remain (ADR-0012).
func (c *cliEnv) cmdEvidencePurge(args []string) error {
	fs := c.flags("evidence-purge")
	dbPath := c.dbFlag(fs)
	taskID := fs.String("task", "", "terminal task id (accepted|cancelled|outcome_resolved)")
	reason := fs.String("reason", "", "why (required, recorded in the approval and audit)")
	approval := fs.String("approval", "", "approved approval id to execute (see owner-approvals)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	if *approval == "" {
		if *taskID == "" {
			return fmt.Errorf("--task is required (or --approval to execute)")
		}
		req, err := st.RequestEvidencePurge(*taskID, "maestro", *reason, now)
		if err != nil {
			return err
		}
		alertApprovalRequest(st, req)
		fmt.Fprintf(c.stdout, "evidence purge for task %s waits for owner approval %s; after owner-approve, run evidence-purge --approval %s\n",
			*taskID, req.ID, req.ID)
		printApproval(c, req)
		return nil
	}
	result, err := st.ExecuteEvidencePurge(*approval, "maestro", now)
	if err != nil {
		return err
	}
	_, _ = st.ClearAlerts("owner_approval_needed:"+*approval, result.TaskID, now)
	fmt.Fprintf(c.stdout,
		"purged task %s evidence: queue_deleted=%d queue_pending_kept=%d artifact_content_purged=%d artifact_chunks_deleted=%d canonical_purged=%d project_brief_tombstoned=%v effects_redacted=%d receipts_redacted=%d false_commits_redacted=%d overrides_redacted=%d approvals_redacted=%d envelope_digest=%s\n",
		result.TaskID, result.QueueDeleted, result.QueuePendingKept,
		result.ArtifactContentPurged, result.ArtifactChunksDeleted, result.CanonicalPurged,
		result.ProjectBriefTombstoned, result.EffectsRedacted, result.ReceiptsRedacted,
		result.FalseCommitsRedacted, result.OverridesRedacted, result.ApprovalsRedacted,
		result.EnvelopeDigest)
	if result.QueuePendingKept > 0 {
		fmt.Fprintf(c.stderr,
			"note: %d unacknowledged envelope(s) for task %s were kept (purge never silently loses undelivered mail); purge again after acknowledgement to remove them\n",
			result.QueuePendingKept, result.TaskID)
	}
	return nil
}
