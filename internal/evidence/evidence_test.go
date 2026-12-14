package evidence

import (
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
)

var at = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func TestDeleteAndDeletedRoundTrip(t *testing.T) {
	raw, err := MarshalDelete(Delete{
		TaskID: "task-1", Reason: ReasonRetentionExpired, ClosedAt: at,
		PurgeDigest: strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	d, err := ParseDelete(raw)
	if err != nil || d.TaskID != "task-1" || d.Reason != ReasonRetentionExpired {
		t.Fatalf("delete = %+v err=%v", d, err)
	}
	if got := TaskIDOf(protocol.MessageEvidenceDelete, raw); got != "task-1" {
		t.Fatalf("TaskIDOf = %q", got)
	}
	raw, err = MarshalDeleted(Deleted{
		TaskID: "task-1", OrderEnvelopeID: "m-del-1", Scope: ScopeClientStore,
		InboundDeleted: 3, OutboundDeleted: 2, ArtifactFilesDeleted: 1,
		ArtifactRecordsDeleted: 1, CompletedAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	ack, err := ParseDeleted(raw)
	if err != nil || ack.InboundDeleted != 3 || ack.Scope != ScopeClientStore {
		t.Fatalf("deleted = %+v err=%v", ack, err)
	}
	if err := ValidatePayload(protocol.MessageTaskResult, []byte(`{}`)); err != nil {
		t.Fatalf("unrelated type validated: %v", err)
	}
}

func TestDeleteAndDeletedRejectBadShapes(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for name, payload := range map[string]string{
		"unknown field":  `{"task_id":"task-1","reason":"owner_purge","closed_at":"2026-12-13T10:00:00Z","purge_digest":"` + digest + `","extra":1}`,
		"bad reason":     `{"task_id":"task-1","reason":"because","closed_at":"2026-12-13T10:00:00Z","purge_digest":"` + digest + `"}`,
		"missing closed": `{"task_id":"task-1","reason":"owner_purge","purge_digest":"` + digest + `"}`,
		"bad digest":     `{"task_id":"task-1","reason":"owner_purge","closed_at":"2026-12-13T10:00:00Z","purge_digest":"xyz"}`,
		"space task":     `{"task_id":"task 1","reason":"owner_purge","closed_at":"2026-12-13T10:00:00Z","purge_digest":"` + digest + `"}`,
	} {
		if _, err := ParseDelete([]byte(payload)); err == nil {
			t.Errorf("%s: delete accepted", name)
		}
	}
	for name, payload := range map[string]string{
		"wrong scope":    `{"task_id":"task-1","order_envelope_id":"m-1","scope":"everywhere","inbound_deleted":0,"outbound_deleted":0,"artifact_files_deleted":0,"artifact_records_deleted":0,"completed_at":"2026-12-13T10:00:00Z"}`,
		"negative count": `{"task_id":"task-1","order_envelope_id":"m-1","scope":"client_store","inbound_deleted":-1,"outbound_deleted":0,"artifact_files_deleted":0,"artifact_records_deleted":0,"completed_at":"2026-12-13T10:00:00Z"}`,
		"huge count":     `{"task_id":"task-1","order_envelope_id":"m-1","scope":"client_store","inbound_deleted":100001,"outbound_deleted":0,"artifact_files_deleted":0,"artifact_records_deleted":0,"completed_at":"2026-12-13T10:00:00Z"}`,
		"missing order":  `{"task_id":"task-1","scope":"client_store","inbound_deleted":0,"outbound_deleted":0,"artifact_files_deleted":0,"artifact_records_deleted":0,"completed_at":"2026-12-13T10:00:00Z"}`,
	} {
		if _, err := ParseDeleted([]byte(payload)); err == nil {
			t.Errorf("%s: deleted accepted", name)
		}
	}
}
