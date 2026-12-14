package maestro

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Evidence access (ADR-0012): file.request distributes only to
// the artifact's submitter/creator and its task's participants.
// A member with no part in the task gets a visible, audited
// refusal and no bytes; the owner export carries the result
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

	// Reviewer-a has no seat and no part in task-1: refused, no
	// manifest/chunk distribution queued, refusal audited.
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
		t.Fatal("artifact request refusal not audited")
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
