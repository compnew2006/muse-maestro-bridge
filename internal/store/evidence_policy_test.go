package store

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/evidence"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

func TestEvidencePolicyBoundsAndOwnerSet(t *testing.T) {
	st, _ := openTemp(t)
	policy, ownerSet, err := st.EvidencePolicy()
	if err != nil || ownerSet || policy != DefaultEvidencePolicy() {
		t.Fatalf("default policy = %+v ownerSet=%v err=%v", policy, ownerSet, err)
	}
	for _, bad := range []EvidencePolicy{
		{RetentionDays: 6, WarningDays: 1, ParticipantAccessDays: 0},
		{RetentionDays: 731, WarningDays: 1, ParticipantAccessDays: 0},
		{RetentionDays: 90, WarningDays: 0, ParticipantAccessDays: 30},
		{RetentionDays: 90, WarningDays: 31, ParticipantAccessDays: 30},
		{RetentionDays: 14, WarningDays: 14, ParticipantAccessDays: 0},
		{RetentionDays: 90, WarningDays: 14, ParticipantAccessDays: 91},
		{RetentionDays: 30, WarningDays: 7, ParticipantAccessDays: 31},
		{RetentionDays: 90, WarningDays: 14, ParticipantAccessDays: -1},
	} {
		if err := st.SetEvidencePolicy(bad, "owner", "test", t0); err == nil {
			t.Fatalf("out-of-bounds policy accepted: %+v", bad)
		}
	}
	if err := st.SetEvidencePolicy(EvidencePolicy{60, 10, 20}, "owner", "", t0); err == nil {
		t.Fatal("policy change without reason accepted")
	}
	if err := st.SetEvidencePolicy(EvidencePolicy{60, 10, 20}, "owner", "quarter is too long for us", t0); err != nil {
		t.Fatal(err)
	}
	policy, ownerSet, err = st.EvidencePolicy()
	if err != nil || !ownerSet || policy.RetentionDays != 60 {
		t.Fatalf("owner policy = %+v ownerSet=%v err=%v", policy, ownerSet, err)
	}
	audit, err := st.AuditForSubject("evidence_policy")
	if err != nil || len(audit) != 1 || audit[0].Kind != "evidence.policy_updated" ||
		!strings.Contains(audit[0].Detail, "quarter is too long") {
		t.Fatalf("policy audit = %+v err=%v", audit, err)
	}
}

func TestParticipantAccessExpiresAfterClosure(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	taskRecord, _, err := st.GetTask("task-1")
	if err != nil || taskRecord.ClosedAt == nil {
		t.Fatalf("closed_at missing: %+v err=%v", taskRecord, err)
	}
	closed := *taskRecord.ClosedAt
	// Day 29: executor and reviewer still fetch.
	for _, member := range []string{"worker-a", "reviewer-a"} {
		access, err := st.CanAccessArtifact(member, "art-1", 0, closed.Add(29*24*time.Hour))
		if err != nil || !access.Allowed || access.Expired {
			t.Fatalf("%s at +29d = %+v err=%v", member, access, err)
		}
	}
	// Day 30 (expiry instant): refused as expired, with dates.
	for _, member := range []string{"worker-a", "reviewer-a"} {
		access, err := st.CanAccessArtifact(member, "art-1", 0, closed.Add(30*24*time.Hour))
		if err != nil || access.Allowed || !access.Expired ||
			access.AccessExpiresAt == nil ||
			!access.AccessExpiresAt.Equal(closed.Add(30*24*time.Hour)) {
			t.Fatalf("%s at +30d = %+v err=%v", member, access, err)
		}
	}
	// Owner-configured shorter access applies.
	if err := st.SetEvidencePolicy(EvidencePolicy{90, 14, 7}, "owner", "shorter follow-up", t0); err != nil {
		t.Fatal(err)
	}
	access, err := st.CanAccessArtifact("worker-a", "art-1", 0, closed.Add(8*24*time.Hour))
	if err != nil || access.Allowed || !access.Expired {
		t.Fatalf("worker-a at +8d under 7d policy = %+v err=%v", access, err)
	}
}

func TestEvidenceRetentionWarnsThenPurgesWithOrders(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	taskRecord, _, _ := st.GetTask("task-1")
	closed := *taskRecord.ClosedAt

	// Before the warning window: nothing.
	res, err := st.ApplyEvidenceRetention("maestro", closed.Add(75*24*time.Hour))
	if err != nil || len(res.Warned) != 0 || len(res.Purged) != 0 {
		t.Fatalf("early retention = %+v err=%v", res, err)
	}
	// Warning window (day 76): warned, alert persisted, not purged.
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(76*24*time.Hour))
	if err != nil || len(res.Warned) != 1 || len(res.Purged) != 0 {
		t.Fatalf("warning retention = %+v err=%v", res, err)
	}
	alerts, err := st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	foundWarning := false
	for _, alert := range alerts {
		if alert.Kind == "evidence_retention_warning" && alert.Member == "task-1" {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("warning alert missing: %+v", alerts)
	}
	// Day 89: still inside the promised grace.
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(89*24*time.Hour))
	if err != nil || len(res.Purged) != 0 {
		t.Fatalf("grace retention = %+v err=%v", res, err)
	}
	// Day 90: purged — acked AND unacked task mail, artifact
	// content; orders created for both participants.
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(90*24*time.Hour))
	if err != nil || len(res.Purged) != 1 {
		t.Fatalf("due retention = %+v err=%v", res, err)
	}
	purged := res.Purged[0]
	if purged.QueueDeleted < 3 || // acked result/review + unacked notice (+ lifecycle notices) purged.QueuePendingKept != 0 ||
		purged.ArtifactContentPurged != 1 || purged.DeletionOrdersCreated != 2 {
		t.Fatalf("policy purge = %+v", purged)
	}
	queue, err := st.QueueForTask("task-1")
	if err != nil || len(queue) != 0 {
		t.Fatalf("queue after policy purge = %+v err=%v", queue, err)
	}
	orders, err := st.EvidenceDeletionOrders("task-1")
	if err != nil || len(orders) != 2 {
		t.Fatalf("orders = %+v err=%v", orders, err)
	}
	for _, order := range orders {
		if order.State != "pending" || order.Reason != evidence.ReasonRetentionExpired {
			t.Fatalf("order = %+v", order)
		}
	}
	lifecycle, found, err := st.EvidenceLifecycleFor("task-1")
	if err != nil || !found || lifecycle.PurgedAt == nil ||
		lifecycle.PurgeReason != evidence.ReasonRetentionExpired ||
		lifecycle.PurgeDigest != purged.EnvelopeDigest {
		t.Fatalf("lifecycle = %+v found=%v err=%v", lifecycle, found, err)
	}
	// Idempotent: a second pass warns/purges nothing.
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(120*24*time.Hour))
	if err != nil || len(res.Warned) != 0 || len(res.Purged) != 0 {
		t.Fatalf("second retention = %+v err=%v", res, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceRetentionLegacyOverdueWarnsFirstAndHoldBlocks(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	taskRecord, _, _ := st.GetTask("task-1")
	closed := *taskRecord.ClosedAt
	// First pass long after the retention date (upgrade over old
	// tasks): warning plus full grace, no surprise deletion.
	late := closed.Add(400 * 24 * time.Hour)
	res, err := st.ApplyEvidenceRetention("maestro", late)
	if err != nil || len(res.Warned) != 1 || len(res.Purged) != 0 {
		t.Fatalf("legacy first pass = %+v err=%v", res, err)
	}
	if want := late.Add(14 * 24 * time.Hour); !res.Warned[0].DeleteAfter.Equal(want) {
		t.Fatalf("legacy delete_after = %v, want %v", res.Warned[0].DeleteAfter, want)
	}
	// Hold blocks deletion even past the promised date.
	if err := st.SetEvidenceHold("task-1", true, "owner", "dispute open", late); err != nil {
		t.Fatal(err)
	}
	res, err = st.ApplyEvidenceRetention("maestro", late.Add(30*24*time.Hour))
	if err != nil || len(res.Purged) != 0 || res.HeldSkipped != 1 {
		t.Fatalf("held retention = %+v err=%v", res, err)
	}
	// Release: the warned date already passed, so the next pass
	// purges (the owner held and released with eyes open).
	if err := st.SetEvidenceHold("task-1", false, "owner", "dispute closed", late.Add(30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	res, err = st.ApplyEvidenceRetention("maestro", late.Add(31*24*time.Hour))
	if err != nil || len(res.Purged) != 1 {
		t.Fatalf("released retention = %+v err=%v", res, err)
	}
	// A hold after purge answers with a clear note.
	if err := st.SetEvidenceHold("task-1", true, "owner", "too late", late.Add(32*24*time.Hour)); err == nil {
		t.Fatal("hold after purge accepted")
	}
}

func TestEvidenceRetentionPolicyShorteningKeepsWarnedDate(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	taskRecord, _, _ := st.GetTask("task-1")
	closed := *taskRecord.ClosedAt
	res, err := st.ApplyEvidenceRetention("maestro", closed.Add(76*24*time.Hour))
	if err != nil || len(res.Warned) != 1 {
		t.Fatalf("warn = %+v err=%v", res, err)
	}
	// Owner shortens retention below the warned date: deletion
	// still waits for the date the warning promised.
	if err := st.SetEvidencePolicy(EvidencePolicy{30, 7, 7}, "owner", "shorten", closed.Add(77*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(80*24*time.Hour))
	if err != nil || len(res.Purged) != 0 {
		t.Fatalf("shortened retention purged early: %+v err=%v", res, err)
	}
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(90*24*time.Hour))
	if err != nil || len(res.Purged) != 1 {
		t.Fatalf("warned-date retention = %+v err=%v", res, err)
	}
}

func TestEvidenceDeletionAckRecordedOnce(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordResult("task-1", "worker-a", "env-r1", t0); err != nil {
		t.Fatal(err)
	}
	// Seed an order directly (purge paths create them; here the
	// ack recording is under test).
	if _, err := st.db.Exec(
		`INSERT INTO evidence_deletion_orders (task_id, member, state, reason, order_envelope_id, attempts, requested_at, sent_at)
		 VALUES ('task-1', 'worker-a', 'sent', 'retention_expired', 'env-del1', 1, ?, ?)`,
		nanos(t0), nanos(t0)); err != nil {
		t.Fatal(err)
	}
	ack := evidence.Deleted{
		TaskID: "task-1", OrderEnvelopeID: "env-del1", Scope: evidence.ScopeClientStore,
		InboundDeleted: 3, OutboundDeleted: 2, ArtifactFilesDeleted: 1,
		ArtifactRecordsDeleted: 1, CompletedAt: t0,
	}
	payload, err := evidence.MarshalDeleted(ack)
	if err != nil {
		t.Fatal(err)
	}
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "env-ack1", IdempotencyKey: "env-ack1", From: "worker-a", To: "maestro",
		Type: protocol.MessageEvidenceDeleted, TaskID: "task-1",
		Scope: protocol.ScopePrivate, Payload: payload, SentAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(worker, maestro.Public()); err != nil {
		t.Fatal(err)
	}
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	opts := AcceptOptions{EvidenceDeleted: &ack}
	if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0); err != nil {
		t.Fatal(err)
	}
	// Duplicate redelivery does not double-record.
	dup, err := st.AcceptEnvelopeWithOptions(env, wire, true, false, opts, t0)
	if err != nil || !dup.Duplicate {
		t.Fatalf("duplicate ack = %+v err=%v", dup, err)
	}
	orders, err := st.EvidenceDeletionOrders("task-1")
	if err != nil || len(orders) != 1 || orders[0].State != "acked" ||
		orders[0].InboundDeleted != 3 || orders[0].OutboundDeleted != 2 ||
		orders[0].ArtifactFilesDeleted != 1 || orders[0].AckedAt == nil {
		t.Fatalf("orders after ack = %+v err=%v", orders, err)
	}
	audit, err := st.AuditForSubject("task-1")
	if err != nil {
		t.Fatal(err)
	}
	acks := 0
	for _, e := range audit {
		if e.Kind == "evidence.deletion_acknowledged" {
			acks++
		}
	}
	if acks != 1 {
		t.Fatalf("deletion ack audit entries = %d, want 1", acks)
	}
}

func TestClosedAtStampedPreservedCleared(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	record, _, _ := st.GetTask("task-1")
	if record.ClosedAt != nil {
		t.Fatalf("open task closed_at = %v", record.ClosedAt)
	}
	if _, err := st.RecordAccept("task-1", "worker-a", true, "", "env-a1", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordResult("task-1", "worker-a", "env-r1", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.OpenReview("task-1", []string{"reviewer-a"}, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	acceptedAt := t0.Add(time.Hour)
	if _, err := st.recordTaskEvent("task-1", "reviewer-a", "env-v1",
		verdictEvent(task.VerdictAccept, "env-r1", 1), acceptedAt); err != nil {
		t.Fatal(err)
	}
	record, _, _ = st.GetTask("task-1")
	if record.ClosedAt == nil || !record.ClosedAt.Equal(acceptedAt) {
		t.Fatalf("closed_at = %v, want %v", record.ClosedAt, acceptedAt)
	}
}

// Review repair P1-1 (PR #44): a pre-emptive evidence.deleted
// ack — no order, an unsent order, or a mismatched order
// envelope — closes and creates nothing; it is audited and
// alerted, and the real sent order still closes on its ack.
func TestEvidenceDeletionPreemptiveAckClosesNothing(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	createNamed(t, st, "task-1", "worker-a", task.SideEffectRepeatable)
	sendAck := func(envID, orderEnvID string) {
		t.Helper()
		ack := evidence.Deleted{
			TaskID: "task-1", OrderEnvelopeID: orderEnvID,
			Scope: evidence.ScopeClientStore, InboundDeleted: 1, CompletedAt: t0,
		}
		payload, err := evidence.MarshalDeleted(ack)
		if err != nil {
			t.Fatal(err)
		}
		env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
			ID: envID, IdempotencyKey: envID, From: "worker-a", To: "maestro",
			Type: protocol.MessageEvidenceDeleted, TaskID: "task-1",
			Scope: protocol.ScopePrivate, Payload: payload, SentAt: t0,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := env.Seal(worker, maestro.Public()); err != nil {
			t.Fatal(err)
		}
		wire, err := protocol.Encode(env)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AcceptEnvelopeWithOptions(env, wire, true, false,
			AcceptOptions{EvidenceDeleted: &ack}, t0); err != nil {
			t.Fatal(err)
		}
	}
	orders := func() []EvidenceDeletionOrder {
		t.Helper()
		got, err := st.EvidenceDeletionOrders("task-1")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// No order exists: the ack creates no acked row.
	sendAck("env-ack-early", "env-del1")
	if got := orders(); len(got) != 0 {
		t.Fatalf("pre-emptive ack created an order: %+v", got)
	}
	// An unsent (pending) order is not closed by an ack naming it.
	if _, err := st.db.Exec(
		`INSERT INTO evidence_deletion_orders (task_id, member, state, reason, requested_at)
		 VALUES ('task-1', 'worker-a', 'pending', 'retention_expired', ?)`,
		nanos(t0)); err != nil {
		t.Fatal(err)
	}
	sendAck("env-ack-pending", "env-del1")
	if got := orders(); len(got) != 1 || got[0].State != "pending" || got[0].AckedAt != nil {
		t.Fatalf("ack closed an unsent order: %+v", got)
	}
	// Sent under env-del1: an ack naming another envelope does
	// not close it.
	if err := st.MarkEvidenceOrderSent("task-1", "worker-a", "env-del1", t0); err != nil {
		t.Fatal(err)
	}
	sendAck("env-ack-wrong", "env-other")
	if got := orders(); len(got) != 1 || got[0].State != "sent" || got[0].AckedAt != nil {
		t.Fatalf("mismatched ack closed the order: %+v", got)
	}
	// The matching ack closes it.
	sendAck("env-ack-real", "env-del1")
	if got := orders(); len(got) != 1 || got[0].State != "acked" || got[0].AckedAt == nil {
		t.Fatalf("matching ack did not close the order: %+v", got)
	}
	// The three unmatched acks were audited and alerted.
	audit, err := st.AuditForSubject("task-1")
	if err != nil {
		t.Fatal(err)
	}
	unmatched := 0
	for _, e := range audit {
		if e.Kind == "evidence.deletion_ack_unmatched" {
			unmatched++
		}
	}
	if unmatched != 3 {
		t.Fatalf("unmatched ack audit entries = %d, want 3", unmatched)
	}
	alerts, err := st.ListAlerts(true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, alert := range alerts {
		if alert.Kind == "evidence_deletion_ack_unmatched" && alert.Member == "worker-a" {
			found = true
		}
	}
	if !found {
		t.Fatalf("unmatched ack alert missing: %+v", alerts)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// ackOrderDirect records a matching ack for a sent order inside
// a transaction (the envelope path is covered separately).
func ackOrderDirect(t *testing.T, st *Store, taskID, member, orderEnvID string, at time.Time) {
	t.Helper()
	if err := st.MarkEvidenceOrderSent(taskID, member, orderEnvID, at); err != nil {
		t.Fatal(err)
	}
	err := st.withTx(func(tx *sql.Tx) error {
		return recordEvidenceDeletedTx(tx, member, evidence.Deleted{
			TaskID: taskID, OrderEnvelopeID: orderEnvID,
			Scope: evidence.ScopeClientStore, InboundDeleted: 1, CompletedAt: at,
		}, at)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Review repair P1-2 (PR #44): unacked mail an owner purge kept
// does not escape finite retention. At +400 days the retention
// pass warns (the task never warned), then purges the remainder
// after the grace, reopening the acked order and creating none.
func TestEvidenceRetentionPurgesOwnerPurgeRemainder(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	taskRecord, _, _ := st.GetTask("task-1")
	closed := *taskRecord.ClosedAt

	req, err := st.RequestEvidencePurge("task-1", "maestro", "owner asked", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	result, err := st.ExecuteEvidencePurge(req.ID, "maestro", t0)
	if err != nil {
		t.Fatal(err)
	}
	if result.QueuePendingKept != 1 || result.DeletionOrdersCreated != 2 {
		t.Fatalf("owner purge = %+v", result)
	}
	ackOrderDirect(t, st, "task-1", "worker-a", "env-del-w", t0)
	// Reviewer's order is sent but unacked when the remainder
	// purge lands: it too reopens for a fresh order envelope.
	if err := st.MarkEvidenceOrderSent("task-1", "reviewer-a", "env-del-r", t0); err != nil {
		t.Fatal(err)
	}

	// +400 days: the remainder is still on the clock; the pass
	// warns first instead of deleting unwarned.
	late := closed.Add(400 * 24 * time.Hour)
	preview, err := st.EvidenceRetentionPreviewAt(late)
	if err != nil || len(preview.Tasks) != 1 || !preview.Tasks[0].Purged {
		t.Fatalf("preview at +400d = %+v err=%v", preview, err)
	}
	res, err := st.ApplyEvidenceRetention("maestro", late)
	if err != nil || len(res.Warned) != 1 || len(res.Purged) != 0 {
		t.Fatalf("retention at +400d = %+v err=%v", res, err)
	}
	// After the warning grace the remainder is purged: exactly
	// the one unacked envelope (no double count), no new orders,
	// the acked and sent-unacked orders reopened for the new
	// deletion cycle.
	res, err = st.ApplyEvidenceRetention("maestro", late.Add(14*24*time.Hour))
	if err != nil || len(res.Purged) != 1 {
		t.Fatalf("retention after grace = %+v err=%v", res, err)
	}
	purged := res.Purged[0]
	if purged.QueueDeleted != 1 || purged.DeletionOrdersCreated != 0 ||
		purged.DeletionOrdersReopened != 2 {
		t.Fatalf("remainder purge = %+v", purged)
	}
	queue, err := st.QueueForTask("task-1")
	if err != nil || len(queue) != 0 {
		t.Fatalf("queue after remainder purge = %+v err=%v", queue, err)
	}
	orders, err := st.EvidenceDeletionOrders("task-1")
	if err != nil || len(orders) != 2 {
		t.Fatalf("orders = %+v err=%v", orders, err)
	}
	for _, order := range orders {
		if order.State != "pending" || order.AckedAt != nil {
			t.Fatalf("order after remainder purge = %+v, want pending unacked", order)
		}
	}
	// Nothing remains: further passes are no-ops.
	res, err = st.ApplyEvidenceRetention("maestro", late.Add(60*24*time.Hour))
	if err != nil || len(res.Warned) != 0 || len(res.Purged) != 0 {
		t.Fatalf("retention after remainder gone = %+v err=%v", res, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Review repair P1-2 (PR #44): content arriving after a
// retention purge is purged by the next pass (the warning date
// already passed) and acked orders reopen for it.
func TestEvidenceRetentionPurgesLateContentAfterPurge(t *testing.T) {
	st, _ := openTemp(t)
	acceptedTaskWithEvidence(t, st)
	taskRecord, _, _ := st.GetTask("task-1")
	closed := *taskRecord.ClosedAt
	if _, err := st.ApplyEvidenceRetention("maestro", closed.Add(76*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	res, err := st.ApplyEvidenceRetention("maestro", closed.Add(90*24*time.Hour))
	if err != nil || len(res.Purged) != 1 {
		t.Fatalf("retention purge = %+v err=%v", res, err)
	}
	// Exact deleted count: 2 acked + 1 pending, counted once.
	if got := res.Purged[0].QueueDeleted; got != 3 {
		t.Fatalf("queue deleted = %d, want 3 (2 acked + 1 pending, no double count)", got)
	}
	ackOrderDirect(t, st, "task-1", "worker-a", "env-del-w", closed.Add(91*24*time.Hour))
	ackOrderDirect(t, st, "task-1", "reviewer-a", "env-del-r", closed.Add(91*24*time.Hour))

	// Late content: a queue envelope and artifact bytes land
	// after the purge.
	if _, err := st.db.Exec(
		`INSERT INTO queue (envelope_id, from_member, to_member, type, task_id, wire, status, enqueued_at)
		 VALUES ('env-late', 'worker-a', 'maestro', 'task.result', 'task-1', 'late-wire', 'queued', ?)`,
		nanos(closed.Add(92*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`UPDATE artifact_versions SET content = 'late bytes'
		 WHERE artifact_id = 'art-1' AND version = 1`); err != nil {
		t.Fatal(err)
	}
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(93*24*time.Hour))
	if err != nil || len(res.Purged) != 1 {
		t.Fatalf("late-content retention = %+v err=%v", res, err)
	}
	purged := res.Purged[0]
	if purged.QueueDeleted != 1 || purged.ArtifactContentPurged != 1 ||
		purged.DeletionOrdersCreated != 0 || purged.DeletionOrdersReopened != 2 {
		t.Fatalf("late-content purge = %+v", purged)
	}
	orders, err := st.EvidenceDeletionOrders("task-1")
	if err != nil || len(orders) != 2 {
		t.Fatalf("orders = %+v err=%v", orders, err)
	}
	for _, order := range orders {
		if order.State != "pending" || order.AckedAt != nil || order.OrderEnvelopeID != "" {
			t.Fatalf("reopened order = %+v, want pending with cleared ack", order)
		}
	}
	res, err = st.ApplyEvidenceRetention("maestro", closed.Add(120*24*time.Hour))
	if err != nil || len(res.Purged) != 0 {
		t.Fatalf("retention after late content gone = %+v err=%v", res, err)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}
