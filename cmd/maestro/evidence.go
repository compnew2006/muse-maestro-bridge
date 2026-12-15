package main

// Evidence CLI (ADR-0012/0013): owner export, owner-approved
// evidence purge, finite retention policy/preview/hold, and
// deletion-order status, on the maestro's local operator
// surface only.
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
	"wakilmesh/internal/store"
)

// cmdEvidenceExport writes one task's evidence bundle for the
// owner: 0600, keeps the existing file instead of overwriting, intent audited before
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
		return fmt.Errorf("evidence export stopped: audit failed: %w", err)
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
		"purged task %s evidence: queue_deleted=%d queue_pending_kept=%d artifact_content_purged=%d artifact_chunks_deleted=%d canonical_purged=%d project_brief_tombstoned=%v effects_redacted=%d receipts_redacted=%d false_commits_redacted=%d overrides_redacted=%d approvals_redacted=%d deletion_orders_created=%d deletion_orders_reopened=%d participants=%v envelope_digest=%s\n",
		result.TaskID, result.QueueDeleted, result.QueuePendingKept,
		result.ArtifactContentPurged, result.ArtifactChunksDeleted, result.CanonicalPurged,
		result.ProjectBriefTombstoned, result.EffectsRedacted, result.ReceiptsRedacted,
		result.FalseCommitsRedacted, result.OverridesRedacted, result.ApprovalsRedacted,
		result.DeletionOrdersCreated, result.DeletionOrdersReopened,
		result.Participants, result.EnvelopeDigest)
	fmt.Fprintln(c.stderr, "signed deletion orders dispatch on serve (startup/heartbeat/retention) or evidence-retention --apply; track acknowledgements with evidence-orders")
	if result.QueuePendingKept > 0 {
		fmt.Fprintf(c.stderr,
			"note: %d unacknowledged envelope(s) for task %s were kept (purge never silently loses undelivered mail); they stay on the retention clock and are deleted by policy after warning, or purge again after acknowledgement\n",
			result.QueuePendingKept, result.TaskID)
	}
	return nil
}

// cmdEvidencePolicy shows or sets the finite evidence retention
// policy (ADR-0013). Setting is an owner act recorded with its
// reason; bounds are enforced by the store.
func (c *cliEnv) cmdEvidencePolicy(args []string) error {
	fs := c.flags("evidence-policy")
	dbPath := c.dbFlag(fs)
	set := fs.Bool("set", false, "persist owner-set policy values below")
	retentionDays := fs.Int("retention-days", 0, "days after closure before evidence/mail/results deletion (7..730)")
	warningDays := fs.Int("warning-days", 0, "owner warning days before deletion (1..30, < retention)")
	accessDays := fs.Int("participant-access-days", -1, "days after closure participants may fetch artifacts (0..90)")
	reason := fs.String("reason", "", "why (required with --set, audited)")
	actor := fs.String("actor", "owner", "who is setting the policy (audited)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if *set {
		policy := store.EvidencePolicy{
			RetentionDays: *retentionDays, WarningDays: *warningDays,
			ParticipantAccessDays: *accessDays,
		}
		if err := st.SetEvidencePolicy(policy, *actor, *reason, time.Now().UTC()); err != nil {
			return err
		}
		fmt.Fprintf(c.stdout, "evidence policy set by %s: retention=%dd warning=%dd participant_access=%dd (audited; warned tasks keep their promised deletion date)\n",
			*actor, policy.RetentionDays, policy.WarningDays, policy.ParticipantAccessDays)
		return nil
	}
	policy, ownerSet, err := st.EvidencePolicy()
	if err != nil {
		return err
	}
	source := "default (ADR-0013)"
	if ownerSet {
		source = "owner-set"
	}
	fmt.Fprintf(c.stdout, "evidence policy (%s): retention=%dd warning=%dd participant_access=%dd\n",
		source, policy.RetentionDays, policy.WarningDays, policy.ParticipantAccessDays)
	fmt.Fprintln(c.stdout, "bounds: retention 7..730, warning 1..30 and < retention, participant access 0..90 and <= retention; keep-forever is not a setting (hold or export a task instead)")
	return nil
}

// cmdEvidenceRetention previews the retention clock (default) or
// applies one pass with --apply: warn, purge due tasks, dispatch
// signed deletion orders. Serve runs the same pass at startup and
// on the retention ticker.
func (c *cliEnv) cmdEvidenceRetention(args []string) error {
	fs := c.flags("evidence-retention")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	apply := fs.Bool("apply", false, "run one retention pass now (warn + purge due + send deletion orders)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	now := time.Now().UTC()
	if !*apply {
		st, err := c.openStore(*dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		preview, err := st.EvidenceRetentionPreviewAt(now)
		if err != nil {
			return err
		}
		source := "default"
		if preview.OwnerSet {
			source = "owner-set"
		}
		fmt.Fprintf(c.stdout, "evidence retention preview (policy %s: retention=%dd warning=%dd participant_access=%dd); %d closed task(s) on the clock\n",
			source, preview.Policy.RetentionDays, preview.Policy.WarningDays,
			preview.Policy.ParticipantAccessDays, len(preview.Tasks))
		for _, due := range preview.Tasks {
			state := "waiting"
			if due.Held {
				state = "held: " + due.HoldReason
			} else if !now.Before(due.DeleteAfter) && due.WarnedAt != nil {
				state = "due for deletion"
			} else if due.WarnedAt != nil {
				state = "warned " + due.WarnedAt.Format(time.RFC3339)
			} else if !now.Before(due.WarnAt) {
				state = "warning due"
			}
			fmt.Fprintf(c.stdout, "task %s state=%s closed=%s warn_at=%s delete_after=%s participant_access_until=%s %s\n",
				due.TaskID, due.State, due.ClosedAt.Format(time.RFC3339),
				due.WarnAt.Format(time.RFC3339), due.DeleteAfter.Format(time.RFC3339),
				due.AccessExpiresAt.Format(time.RFC3339), state)
		}
		return nil
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	result, sent, err := svc.RunEvidenceRetention(c.ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "evidence retention applied: warned=%d purged=%d held_skipped=%d deletion_orders_sent=%d blocked=%d failed=%d\n",
		len(result.Warned), len(result.Purged), result.HeldSkipped,
		sent.Sent, sent.Blocked, sent.Failed)
	for _, purged := range result.Purged {
		fmt.Fprintf(c.stdout, "purged task %s: queue_deleted=%d artifact_content_purged=%d deletion_orders_created=%d deletion_orders_reopened=%d participants=%v envelope_digest=%s\n",
			purged.TaskID, purged.QueueDeleted, purged.ArtifactContentPurged,
			purged.DeletionOrdersCreated, purged.DeletionOrdersReopened,
			purged.Participants, purged.EnvelopeDigest)
	}
	return nil
}

// cmdEvidenceHold places/releases an owner hold on one task's
// evidence (retention skips held tasks entirely).
func (c *cliEnv) cmdEvidenceHold(hold bool) func([]string) error {
	return func(args []string) error {
		name := "evidence-hold"
		if !hold {
			name = "evidence-release"
		}
		fs := c.flags(name)
		dbPath := c.dbFlag(fs)
		taskID := fs.String("task", "", "task id")
		reason := fs.String("reason", "", "why (required, audited)")
		actor := fs.String("actor", "owner", "who (audited)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *taskID == "" {
			return fmt.Errorf("--task is required")
		}
		st, err := c.openStore(*dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		if err := st.SetEvidenceHold(*taskID, hold, *actor, *reason, time.Now().UTC()); err != nil {
			return err
		}
		verb := "held"
		if !hold {
			verb = "released"
		}
		fmt.Fprintf(c.stdout, "task %s evidence %s by %s (audited)\n", *taskID, verb, *actor)
		return nil
	}
}

// cmdEvidenceOrders lists member deletion orders and their
// acknowledgement state.
func (c *cliEnv) cmdEvidenceOrders(args []string) error {
	fs := c.flags("evidence-orders")
	dbPath := c.dbFlag(fs)
	taskID := fs.String("task", "", "only this task (default all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	orders, err := st.EvidenceDeletionOrders(*taskID)
	if err != nil {
		return err
	}
	if len(orders) == 0 {
		fmt.Fprintln(c.stdout, "no evidence deletion orders")
		return nil
	}
	for _, order := range orders {
		fmt.Fprintf(c.stdout,
			"task %s member=%s state=%s reason=%s attempts=%d requested=%s inbound_deleted=%d outbound_deleted=%d artifact_files_deleted=%d artifact_records_deleted=%d detail=%q\n",
			order.TaskID, order.Member, order.State, order.Reason, order.Attempts,
			order.RequestedAt.Format(time.RFC3339), order.InboundDeleted,
			order.OutboundDeleted, order.ArtifactFilesDeleted,
			order.ArtifactRecordsDeleted, order.Detail)
	}
	fmt.Fprintln(c.stdout, "an acked order proves client-store deletion only; memory/chat/external copies are the member's skill obligation (ADR-0013)")
	return nil
}
