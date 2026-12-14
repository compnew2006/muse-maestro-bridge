package store

import (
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
	// A hold after purge refuses visibly.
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
