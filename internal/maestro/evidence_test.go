package maestro

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/evidence"
	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Evidence access (ADR-0012): file.request distributes only to
// the artifact's submitter/creator and its task's participants.
// A member with no part in the task gets a visible, audited
// decline and no bytes; the owner export carries the result
// content sealed to the maestro and names member-sealed copies
// without fabricating them.
func TestFileRequestAccessCheckedAndExport(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	// Worker uploads an artifact under the task; maestro accepts
	// it canonical.
	manifest, chunks, err := files.Split("art-1", "report.md", 0, []byte("evidence bytes"))
	if err != nil {
		t.Fatal(err)
	}
	mp, _ := files.MarshalManifest(manifest)
	f.submitFrom(t, f.worker, "up-manifest", protocol.MessageFileManifest, "task-1", mp)
	for _, chunk := range chunks {
		chunk.Version = 1
		cp, _ := files.MarshalChunk(chunk)
		f.submitFrom(t, f.worker, "up-chunk", protocol.MessageFileChunk, "task-1", cp)
	}
	if err := f.st.AcceptArtifactVersion("art-1", 1, "maestro", "reviewed", f.now); err != nil {
		t.Fatal(err)
	}

	request := func(from *protocol.Identity, id string) {
		t.Helper()
		rp, _ := files.MarshalRequest(files.Request{ArtifactID: "art-1", Version: 0})
		f.submitFrom(t, from, id, protocol.MessageFileRequest, "task-1", rp)
	}
	pendingTypes := func(member string) []string {
		t.Helper()
		pending, err := f.st.PendingFor(member, 100)
		if err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, item := range pending {
			types = append(types, string(item.Envelope.Type))
		}
		return types
	}

	// Reviewer-a has no seat and no part in task-1: not accepted, no
	// manifest/chunk distribution queued, decline audited.
	request(f.reviewer, "req-reviewer")
	for _, typ := range pendingTypes("reviewer-a") {
		if typ == string(protocol.MessageFileManifest) || typ == string(protocol.MessageFileChunk) {
			t.Fatalf("non-participant received artifact distribution: %v", pendingTypes("reviewer-a"))
		}
	}
	audit, err := f.st.AuditForSubject("art-1")
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	for _, e := range audit {
		if e.Kind == "artifact.request_refused" && e.Actor == "reviewer-a" {
			refused = true
		}
	}
	if !refused {
		t.Fatal("artifact request decline not audited")
	}

	// The submitter/assignee fetches fine: distribution queued.
	request(f.worker, "req-worker")
	found := false
	for _, typ := range pendingTypes("worker-a") {
		if typ == string(protocol.MessageFileManifest) {
			found = true
		}
	}
	if !found {
		t.Fatalf("submitter did not receive artifact distribution: %v", pendingTypes("worker-a"))
	}

	// Owner export: brief present, assign envelope sealed to the
	// worker (named, not opened), artifact hash present, content
	// only on the explicit flag.
	bundle, err := f.svc.ExportEvidence("task-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Task.ID != "task-1" || len(bundle.Artifacts) != 1 ||
		bundle.Artifacts[0].SHA256 != files.HashBytes([]byte("evidence bytes")) ||
		bundle.Artifacts[0].ContentB64 != "" {
		t.Fatalf("export bundle = %+v", bundle.Artifacts)
	}
	sealedNamed := false
	for _, env := range bundle.Envelopes {
		if env.Type == string(protocol.MessageTaskAssign) && env.SealedTo == "worker-a" && env.Payload == nil {
			sealedNamed = true
		}
	}
	if !sealedNamed {
		t.Fatalf("assign envelope not listed as sealed to worker: %+v", bundle.Envelopes)
	}
	withContent, err := f.svc.ExportEvidence("task-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if withContent.Artifacts[0].ContentB64 == "" {
		t.Fatal("explicit artifact content missing from export")
	}
	raw, err := json.Marshal(bundle)
	if err != nil || !strings.Contains(string(raw), `"task-1"`) {
		t.Fatalf("export does not marshal: %v", err)
	}
	// Default export carries no artifact bytes anywhere, chunk
	// envelopes included (PR #40 review repair).
	if strings.Contains(string(raw), "ZXZpZGVuY2UgYnl0ZXM=") {
		t.Fatal("default export contains artifact chunk bytes")
	}
	omitted := false
	for _, env := range bundle.Envelopes {
		if env.Type == string(protocol.MessageFileChunk) && env.PayloadOmitted != "" && env.Payload == nil {
			omitted = true
		}
	}
	if !omitted {
		t.Fatalf("chunk envelope payload not marked omitted: %+v", bundle.Envelopes)
	}
	if _, err := f.svc.ExportEvidence("task-nope", false); err == nil {
		t.Fatal("export of unknown task succeeded")
	}
}

// ADR-0013: participant access expires 30 days after closure
// (visible audited decline, no bytes), retention warns then
// purges, deletion orders block on a stale skill and send after
// the member updates, and the signed ack closes the order.
func TestParticipantExpiryRetentionAndDeletionOrders(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-1", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	manifest, chunks, err := files.Split("art-1", "report.md", 0, []byte("evidence bytes"))
	if err != nil {
		t.Fatal(err)
	}
	mp, _ := files.MarshalManifest(manifest)
	f.submitFrom(t, f.worker, "up-manifest", protocol.MessageFileManifest, "task-1", mp)
	for _, chunk := range chunks {
		chunk.Version = 1
		cp, _ := files.MarshalChunk(chunk)
		f.submitFrom(t, f.worker, "up-chunk", protocol.MessageFileChunk, "task-1", cp)
	}
	if err := f.st.AcceptArtifactVersion("art-1", 1, "maestro", "reviewed", f.now); err != nil {
		t.Fatal(err)
	}
	closed := f.now
	if _, err := f.svc.CancelTask(ctx, "task-1", "done testing"); err != nil {
		t.Fatal(err)
	}

	// Day 31: the submitter's fetch is not accepted as expired.
	f.now = closed.Add(31 * 24 * time.Hour)
	rp, _ := files.MarshalRequest(files.Request{ArtifactID: "art-1", Version: 0})
	f.submitFrom(t, f.worker, "req-expired", protocol.MessageFileRequest, "task-1", rp)
	pending, err := f.st.PendingFor("worker-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range pending {
		if item.Envelope.Type == protocol.MessageFileManifest ||
			item.Envelope.Type == protocol.MessageFileChunk {
			t.Fatal("expired participant received artifact distribution")
		}
	}
	audit, err := f.st.AuditForSubject("art-1")
	if err != nil {
		t.Fatal(err)
	}
	expiredDecline := false
	for _, e := range audit {
		if e.Kind == "artifact.request_refused" &&
			strings.Contains(e.Detail, "participant_access_expired") {
			expiredDecline = true
		}
	}
	if !expiredDecline {
		t.Fatal("expired-access decline not audited with its reason")
	}
	// Owner/maestro distribution does not expire.
	if err := f.svc.SendArtifact(ctx, "worker-a", "art-1", 1, "owner-send"); err != nil {
		t.Fatalf("maestro file-send after participant expiry: %v", err)
	}

	// Retention: warn at day 76, purge at day 90.
	f.now = closed.Add(76 * 24 * time.Hour)
	result, _, err := f.svc.RunEvidenceRetention(ctx)
	if err != nil || len(result.Warned) != 1 || len(result.Purged) != 0 {
		t.Fatalf("warning pass = %+v err=%v", result, err)
	}
	// Worker is on the old skill when the purge lands: its order
	// blocks visibly instead of sending into a client that
	// cannot parse it.
	if err := f.st.TouchAnnounce("worker-a", "wakilmesh/1.17.0", nil, f.now); err != nil {
		t.Fatal(err)
	}
	f.now = closed.Add(90 * 24 * time.Hour)
	result, sent, err := f.svc.RunEvidenceRetention(ctx)
	if err != nil || len(result.Purged) != 1 {
		t.Fatalf("purge pass = %+v err=%v", result, err)
	}
	if sent.Blocked == 0 {
		t.Fatalf("stale-skill order not blocked: %+v", sent)
	}
	orders, err := f.st.EvidenceDeletionOrders("task-1")
	if err != nil || len(orders) == 0 {
		t.Fatalf("orders = %+v err=%v", orders, err)
	}
	blocked := false
	for _, order := range orders {
		if order.Member == "worker-a" && order.State == "blocked_stale_skill" {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("worker order not blocked_stale_skill: %+v", orders)
	}
	// Member updates and re-announces: the order sends.
	if err := f.st.TouchAnnounce("worker-a", protocol.CurrentSkillVersion, nil, f.now); err != nil {
		t.Fatal(err)
	}
	sent, err = f.svc.SendEvidenceDeletionOrders(ctx)
	if err != nil || sent.Sent == 0 {
		t.Fatalf("send after update = %+v err=%v", sent, err)
	}
	orders, _ = f.st.EvidenceDeletionOrders("task-1")
	var orderEnvelopeID string
	for _, order := range orders {
		if order.Member == "worker-a" {
			if order.State != "sent" || order.OrderEnvelopeID == "" {
				t.Fatalf("worker order after send = %+v", order)
			}
			orderEnvelopeID = order.OrderEnvelopeID
		}
	}
	// Signed ack closes the order with counts.
	ackPayload, err := evidence.MarshalDeleted(evidence.Deleted{
		TaskID: "task-1", OrderEnvelopeID: orderEnvelopeID,
		Scope: evidence.ScopeClientStore, InboundDeleted: 2,
		OutboundDeleted: 1, CompletedAt: f.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "ack-del", protocol.MessageEvidenceDeleted, "task-1", ackPayload)
	orders, _ = f.st.EvidenceDeletionOrders("task-1")
	for _, order := range orders {
		if order.Member == "worker-a" &&
			(order.State != "acked" || order.InboundDeleted != 2) {
			t.Fatalf("worker order after ack = %+v", order)
		}
	}
	// Direction: a member cannot order deletion, and generic
	// maestro send cannot forge either evidence type.
	deletePayload, err := evidence.MarshalDelete(evidence.Delete{
		TaskID: "task-1", Reason: evidence.ReasonOwnerPurge, ClosedAt: closed,
		PurgeDigest: strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a",
		protocol.MessageEvidenceDelete, "task-1", protocol.ScopePrivate,
		"forge-1", deletePayload); err == nil {
		t.Fatal("generic maestro send forged a deletion order")
	}
}
