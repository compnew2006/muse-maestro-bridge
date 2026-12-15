package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/files"
	"wakilmesh/internal/task"
)

// acceptedTaskWithEvidence drives task-1 to accepted and seeds the
// evidence surfaces ADR-0012 governs: acked result/review queue
// envelopes, one pending notice, artifact content under the task,
// and free-text detail in the effects/false-commit/override logs.
func acceptedTaskWithEvidence(t *testing.T, st *Store) {
	t.Helper()
	maestro, worker, reviewer := seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordResult("task-1", "worker-a", "env-r1", t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	out, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), t0.Add(4*time.Minute))
	if err != nil || out.ReviewState != ReviewAccepted {
		t.Fatalf("verdict = %+v err=%v", out, err)
	}
	// Queue copies: acked result (worker -> maestro), acked review
	// request (maestro -> reviewer), pending notice (maestro ->
	// worker, unacknowledged).
	old := t0.Add(-30 * 24 * time.Hour)
	accept(t, st, sealed(t, worker, maestro.Public(), "env-r1", "task-1", old), true, false, old)
	accept(t, st, sealed(t, maestro, reviewer.Public(), "env-req1", "task-1", old), true, true, old)
	accept(t, st, sealed(t, maestro, worker.Public(), "env-note1", "task-1", old), true, true, old)
	if _, err := st.AckQueue("maestro", []string{"env-r1"}, old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AckQueue("reviewer-a", []string{"env-req1"}, old); err != nil {
		t.Fatal(err)
	}
	// Artifact content submitted under the task.
	content := []byte("evidence bytes")
	if _, err := st.db.Exec(
		`INSERT INTO artifacts (artifact_id, name, canonical_version, created_by, created_at, updated_at)
		 VALUES ('art-1', 'report.md', 1, 'worker-a', ?, ?)`, nanos(t0), nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO artifact_versions
		 (artifact_id, version, base_version, mode, size, sha256, chunk_count, state,
		  conflict, submitted_by, task_id, reference, content, created_at, completed_at,
		  decided_by, decision_reason)
		 VALUES ('art-1', 1, 0, 'transfer', ?, ?, 1, 'complete', 0, 'worker-a', 'task-1',
		         '', ?, ?, ?, 'maestro', 'reviewed')`,
		len(content), files.HashBytes(content), content, nanos(t0), nanos(t0)); err != nil {
		t.Fatal(err)
	}
	// Free-text detail in the append-only logs.
	if _, err := st.db.Exec(
		`INSERT INTO effects (task_id, envelope_id, from_member, effect_type, description,
		 target, idempotency_key, decision, code, rule, at)
		 VALUES ('task-1', 'env-e1', 'worker-a', 'external_send', 'send the report',
		         'client@example', 'k1', 'allow', '', 'in contract', ?)`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO effect_confirmations (effect_seq, task_id, envelope_id, from_member, receipt, at)
		 VALUES (1, 'task-1', 'env-e2', 'worker-a', 'message id 42', ?)`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO false_commits (task_id, envelope_id, from_member, code, detail, at)
		 VALUES ('task-1', 'env-r0', 'worker-a', 'missing_verification_evidence',
		         'no tests_passed evidence', ?)`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO override_events (id, task_id, member, source, action, detail,
		 narrowed_scope, envelope_id, actor, outcome, created_at)
		 VALUES ('ov-1', 'task-1', 'worker-a', 'direct', 'narrow', 'owner said stop at X',
		         'only X', 'env-o1', 'worker-a', 'paused', ?)`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
}

func TestEvidencePurgeOwnerApprovedKeepsHashesAndMetadata(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	before, _, _ := st.GetTask("task-1")
	contractBefore, _ := EffectiveContract(before)

	// No approval, no purge: executing an unknown approval does not accept.
	if _, err := st.ExecuteEvidencePurge("appr-nope", "maestro", t0); err == nil {
		t.Fatal("purge executed without owner approval")
	}
	req, err := st.RequestEvidencePurge("task-1", "maestro", "owner asked to delete content", t0)
	if err != nil {
		t.Fatal(err)
	}
	// Pending approval does not execute.
	if _, err := st.ExecuteEvidencePurge(req.ID, "maestro", t0); err == nil {
		t.Fatal("purge executed on a pending approval")
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	result, err := st.ExecuteEvidencePurge(req.ID, "maestro", t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if result.QueueDeleted != 2 || result.QueuePendingKept != 1 ||
		result.ArtifactContentPurged != 1 || result.EffectsRedacted != 1 ||
		result.ReceiptsRedacted != 1 || result.FalseCommitsRedacted != 1 ||
		result.OverridesRedacted != 1 || !result.BriefTombstoned ||
		result.EnvelopeDigest == "" || result.AcceptedResultEnvelope != "env-r1" {
		t.Fatalf("purge result = %+v", result)
	}
	// One-shot: the approval is spent.
	if _, err := st.ExecuteEvidencePurge(req.ID, "maestro", t0.Add(2*time.Hour)); err == nil {
		t.Fatal("purge approval spent twice")
	}
	// Acked content envelopes gone; pending mail kept, never lost.
	queue, err := st.QueueForTask("task-1")
	if err != nil || len(queue) != 1 || queue[0].Envelope.ID != "env-note1" {
		t.Fatalf("queue after purge = %+v err=%v", queue, err)
	}
	// Artifact bytes gone, hash/size/record remain, fetch does not accept
	// visibly as purged.
	version, _, err := st.ArtifactVersionContent("art-1", 1)
	if !errors.Is(err, ErrArtifactContentPurged) {
		t.Fatalf("purged artifact fetch err = %v", err)
	}
	if version.SHA256 != files.HashBytes([]byte("evidence bytes")) || version.Size != 14 {
		t.Fatalf("artifact record after purge = %+v", version)
	}
	// Brief tombstoned but the contract of record is unchanged.
	after, found, _ := st.GetTask("task-1")
	if !found || after.State != TaskAccepted || after.AcceptedResultEnvelopeID != "env-r1" {
		t.Fatalf("task after purge = %+v", after)
	}
	if !strings.Contains(string(after.AssignPayload), "evidence purged") {
		t.Fatalf("brief not tombstoned: %s", after.AssignPayload)
	}
	contractAfter, _ := EffectiveContract(after)
	if contractAfter.ContextHandle != contractBefore.ContextHandle {
		t.Fatalf("context handle changed by purge: %q -> %q",
			contractBefore.ContextHandle, contractAfter.ContextHandle)
	}
	// Log detail redacted; decisions and codes remain.
	effects, err := st.Effects("task-1")
	if err != nil || len(effects) != 1 || effects[0].Decision != task.EffectAllow ||
		!strings.Contains(effects[0].Description, "evidence purged") ||
		!strings.Contains(effects[0].Receipt, "evidence purged") {
		t.Fatalf("effects after purge = %+v err=%v", effects, err)
	}
	commits, err := st.FalseCommits("task-1")
	if err != nil || len(commits) != 1 || !strings.Contains(commits[0].Detail, "evidence purged") {
		t.Fatalf("false commits after purge = %+v err=%v", commits, err)
	}
	// The purge itself is in the audit chain, and the chain verifies.
	audit, err := st.AuditForSubject("task-1")
	if err != nil {
		t.Fatal(err)
	}
	foundPurge := false
	for _, e := range audit {
		if e.Kind == "evidence.purged" && strings.Contains(e.Detail, result.EnvelopeDigest) {
			foundPurge = true
		}
	}
	if !foundPurge {
		t.Fatal("evidence.purged audit entry with digest missing")
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
	// Append-only still holds outside the purge guard.
	if _, err := st.db.Exec(`UPDATE effects SET description = 'x' WHERE task_id = 'task-1'`); err == nil {
		t.Fatal("effects update outside retention guard accepted")
	}
}

func TestEvidencePurgeRefusesNonTerminalTask(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RequestEvidencePurge("task-1", "maestro", "too early", t0); !errors.Is(err, ErrEvidencePurgeRefused) {
		t.Fatalf("purge of assigned task err = %v", err)
	}
	if _, err := st.RequestEvidencePurge("task-nope", "maestro", "x", t0); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("purge of unknown task err = %v", err)
	}
	if _, err := st.RequestEvidencePurge("task-1", "maestro", "", t0); err == nil {
		t.Fatal("purge without reason accepted")
	}
}

func TestRetentionNeverDeletesTaskEvidence(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	if !DefaultRetentionPolicy().IsZero() {
		t.Fatal("operational retention classes keep forever by default; task evidence is EvidencePolicy")
	}
	if got := DefaultEvidencePolicy(); got.RetentionDays != 90 || got.WarningDays != 14 || got.ParticipantAccessDays != 30 {
		t.Fatalf("default evidence policy = %+v, want 90/14/30", got)
	}
	// Aggressive acked-queue retention: task mail is evidence,
	// owned entirely by EvidencePolicy — operational retention
	// deletes none of it, terminal task or not.
	res, err := st.ApplyRetention(RetentionPolicy{AckedQueue: time.Hour}, "maestro", t0)
	if err != nil {
		t.Fatal(err)
	}
	if res.QueueDeleted != 0 {
		t.Fatalf("retention deleted %d task envelopes, want 0", res.QueueDeleted)
	}
	queue, err := st.QueueForTask("task-1")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, item := range queue {
		ids[item.Envelope.ID] = true
	}
	if !ids["env-r1"] || !ids["env-req1"] || !ids["env-note1"] {
		t.Fatalf("queue after retention = %v", ids)
	}
}

func TestRetentionProtectsNonTerminalTaskMail(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	old := t0.Add(-30 * 24 * time.Hour)
	accept(t, st, sealed(t, worker, maestro.Public(), "env-r1", "task-1", old), true, false, old)
	if _, err := st.AckQueue("maestro", []string{"env-r1"}, old); err != nil {
		t.Fatal(err)
	}
	res, err := st.ApplyRetention(RetentionPolicy{AckedQueue: time.Hour}, "maestro", t0)
	if err != nil {
		t.Fatal(err)
	}
	if res.QueueDeleted != 0 {
		t.Fatalf("retention deleted non-terminal task mail: %+v", res)
	}
}

func TestCanAccessArtifactParticipantsOnly(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	// A second member with no part in task-1.
	other := mustIdentity(t, "worker-b", "worker")
	if _, err := st.RegisterMember(other.Public(), "", nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	for member, want := range map[string]bool{
		"worker-a":   true,  // submitter, creator, assignee
		"reviewer-a": true,  // seated reviewer
		"worker-b":   false, // no part in the task
		"maestro":    false, // maestro distributes by file-send, not fetch
	} {
		access, err := st.CanAccessArtifact(member, "art-1", 0, t0.Add(time.Hour))
		if err != nil {
			t.Fatalf("%s: %v", member, err)
		}
		if access.Allowed != want || access.Record.Version != 1 || access.Expired {
			t.Fatalf("%s access=%+v, want allowed=%v", member, access, want)
		}
	}
	if _, err := st.CanAccessArtifact("worker-a", "art-nope", 0, t0); err == nil {
		t.Fatal("unknown artifact access did not error")
	}
	if _, err := st.CanAccessArtifact("worker-a", "art-1", 9, t0); err == nil {
		t.Fatal("unknown version access did not error")
	}
}

// Review repair (PR #40): purge also tombstones the project-step
// brief copy and deletes incomplete-upload chunk bytes, the
// approval binds the exact scope (a change does not accept unspent), and
// canonical content is warned about in the approval detail.
func TestEvidencePurgeProjectBriefChunksAndScopeBinding(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	// Project-step brief copy + a receiving version with chunks.
	if _, err := st.db.Exec(
		`INSERT INTO projects (project_id, title, goal, state, spec_hash, created_by, created_at, updated_at)
		 VALUES ('proj-1', 'P', 'g', 'running', 'h', 'maestro', ?, ?)`, nanos(t0), nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO project_steps (project_id, step_id, position, title, member, candidates,
		 assign_payload, task_id, state)
		 VALUES ('proj-1', 's1', 0, 'Step', 'worker-a', '[]',
		         '{"goal":"secret goal text"}', 'task-1', 'accepted')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO artifact_versions
		 (artifact_id, version, base_version, mode, size, sha256, chunk_count, state,
		  conflict, submitted_by, task_id, reference, content, created_at)
		 VALUES ('art-1', 2, 1, 'transfer', 5, 'x', 1, 'receiving', 0, 'worker-a', 'task-1', '', NULL, ?)`,
		nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO artifact_chunks (artifact_id, version, idx, sha256, data)
		 VALUES ('art-1', 2, 0, 'y', 'chunk-bytes')`); err != nil {
		t.Fatal(err)
	}

	req, err := st.RequestEvidencePurge("task-1", "maestro", "delete content", t0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(req.Detail, "WARNING") || !strings.Contains(req.Detail, "canonical") {
		t.Fatalf("canonical warning missing from approval detail: %s", req.Detail)
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	// Scope changes after approval (pending notice acked):
	// execution does not accept unspent.
	if _, err := st.AckQueue("worker-a", []string{"env-note1"}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecuteEvidencePurge(req.ID, "maestro", t0); !errors.Is(err, ErrEvidencePurgeRefused) {
		t.Fatalf("scope-changed purge err = %v", err)
	}
	approval, found, err := st.GetApproval(req.ID)
	if err != nil || !found || approval.State != ApprovalApproved {
		t.Fatalf("approval after refused purge = %+v found=%v err=%v", approval, found, err)
	}
	// Fresh request binds the new scope and executes.
	req2, err := st.RequestEvidencePurge("task-1", "maestro", "delete content", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideOwnerApproval(req2.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	result, err := st.ExecuteEvidencePurge(req2.ID, "maestro", t0)
	if err != nil {
		t.Fatal(err)
	}
	if !result.ProjectBriefTombstoned || result.ArtifactChunksDeleted != 1 ||
		result.CanonicalPurged != 1 || result.QueuePendingKept != 0 {
		t.Fatalf("purge result = %+v", result)
	}
	var stepPayload string
	if err := st.db.QueryRow(
		`SELECT assign_payload FROM project_steps WHERE task_id = 'task-1'`).Scan(&stepPayload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stepPayload, "secret goal text") {
		t.Fatalf("project brief survived purge: %s", stepPayload)
	}
	var chunks int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM artifact_chunks`).Scan(&chunks); err != nil || chunks != 0 {
		t.Fatalf("artifact chunks after purge = %d err=%v", chunks, err)
	}
}
