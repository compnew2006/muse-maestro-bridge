package client_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"wakilmesh/internal/client"
	"wakilmesh/internal/evidence"
	"wakilmesh/internal/files"
	"wakilmesh/internal/protocol"
)

// ADR-0013: a signed maestro deletion order deletes this
// member's client-store copies (inbound payloads, outbound wire,
// assembled artifact file/record), queues a signed ack, wakes
// the agent with the remaining obligation, and never touches
// another task's copies. A repeat order acks zeros.
func TestEvidenceDeleteOrderExecutesLocally(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, nil)
	f.join()

	// Inbound copies for task-1 and task-2.
	f.deliverFromMaestro("note-1", protocol.MessageEscalate, "task-1",
		[]byte(`{"kind":"task_cancelled","detail":"secret task one"}`))
	f.deliverFromMaestro("note-2", protocol.MessageEscalate, "task-2",
		[]byte(`{"kind":"task_cancelled","detail":"keep task two"}`))
	// Artifact distribution under task-1 assembles locally.
	manifest, chunks, err := files.Split("art-1", "report.md", 0, []byte("evidence bytes"))
	if err != nil {
		t.Fatal(err)
	}
	manifest.Version = 1
	mp, _ := files.MarshalManifest(manifest)
	f.deliverFromMaestro("dist-manifest", protocol.MessageFileManifest, "task-1", mp)
	for _, chunk := range chunks {
		chunk.Version = 1
		cp, _ := files.MarshalChunk(chunk)
		f.deliverFromMaestro("dist-chunk", protocol.MessageFileChunk, "task-1", cp)
	}
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	received, err := f.client.ReceivedArtifacts()
	if err != nil || len(received) != 1 || received[0].State != "complete" {
		t.Fatalf("received = %+v err=%v", received, err)
	}
	assembledPath := received[0].Path
	if _, err := os.Stat(assembledPath); err != nil {
		t.Fatal(err)
	}

	// A pending outbound copy for task-1 (relay down).
	f.mailbox.setFail(false, true, false)
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageEscalate, TaskID: "task-1",
		Payload:        []byte(`{"kind":"note","detail":"outbound secret"}`),
		IdempotencyKey: "out-1",
	}); err != nil {
		t.Fatal(err)
	}
	f.mailbox.setFail(false, false, false)

	// The signed order arrives and executes on poll.
	order, err := evidence.MarshalDelete(evidence.Delete{
		TaskID: "task-1", Reason: evidence.ReasonRetentionExpired,
		ClosedAt: t0, PurgeDigest: strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.deliverFromMaestro("del-1", protocol.MessageEvidenceDelete, "task-1", order)
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}

	// Task-1 inbound payloads gone; task-2 untouched.
	if item, ok := f.queueByID("note-1"); !ok || len(item.Payload) != 0 {
		del, _ := f.queueByID("del-1")
		t.Fatalf("note-1 after delete = %+v ok=%v order=%+v", item, ok, del)
	}
	if item, ok := f.queueByID("note-2"); !ok ||
		!strings.Contains(string(item.Payload), "keep task two") {
		t.Fatalf("note-2 after delete = %+v ok=%v", item, ok)
	}
	// Assembled file and record gone.
	if _, err := os.Stat(assembledPath); !os.IsNotExist(err) {
		t.Fatalf("assembled file still present: %v", err)
	}
	if received, err := f.client.ReceivedArtifacts(); err != nil || len(received) != 0 {
		t.Fatalf("received after delete = %+v err=%v", received, err)
	}
	// Pending outbound is deleted and never flushes.
	outbound, err := f.client.Outbound(100)
	if err != nil {
		t.Fatal(err)
	}
	deletedOutbound := false
	for _, item := range outbound {
		if item.TaskID == "task-1" && item.Type == protocol.MessageEscalate {
			if item.State != client.StateDeleted {
				t.Fatalf("outbound task-1 state = %q, want deleted", item.State)
			}
			deletedOutbound = true
		}
	}
	if !deletedOutbound {
		t.Fatal("pending outbound copy not marked deleted")
	}
	if _, err := f.client.FlushOutbound(ctx); err != nil {
		t.Fatal(err)
	}
	for _, env := range f.mailbox.envelopesFor(t, "maestro") {
		if env.Type == protocol.MessageEscalate && env.TaskID == "task-1" {
			t.Fatal("deleted outbound envelope flushed to the relay")
		}
	}
	// Signed ack queued/sent to the maestro, bound to the order.
	acks := 0
	for _, env := range f.mailbox.envelopesFor(t, "maestro") {
		if env.Type == protocol.MessageEvidenceDeleted && env.TaskID == "task-1" {
			acks++
			payload, err := env.OpenPayload(f.maestro)
			if err != nil {
				t.Fatal(err)
			}
			ack, err := evidence.ParseDeleted(payload)
			if err != nil {
				t.Fatal(err)
			}
			if ack.OrderEnvelopeID != "del-1" || ack.Scope != evidence.ScopeClientStore ||
				ack.InboundDeleted == 0 || ack.OutboundDeleted != 1 ||
				ack.ArtifactFilesDeleted != 1 || ack.ArtifactRecordsDeleted != 1 {
				t.Fatalf("ack = %+v", ack)
			}
		}
	}
	if acks != 1 {
		t.Fatalf("deletion acks = %d, want 1", acks)
	}
	// Wake summary carries the agent's remaining obligation.
	if item, ok := f.queueByID("del-1"); !ok ||
		!strings.Contains(string(item.Payload), "evidence_deleted_locally") ||
		!strings.Contains(string(item.Payload), "obligation") {
		t.Fatalf("order wake payload = %s ok=%v", item.Payload, ok)
	}

	// Repeat order: executes idempotently, acks zeros.
	f.deliverFromMaestro("del-2", protocol.MessageEvidenceDelete, "task-1", order)
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	acks = 0
	for _, env := range f.mailbox.envelopesFor(t, "maestro") {
		if env.Type != protocol.MessageEvidenceDeleted {
			continue
		}
		acks++
		payload, err := env.OpenPayload(f.maestro)
		if err != nil {
			t.Fatal(err)
		}
		ack, err := evidence.ParseDeleted(payload)
		if err != nil {
			t.Fatal(err)
		}
		if ack.OrderEnvelopeID == "del-2" &&
			(ack.InboundDeleted != 0 || ack.OutboundDeleted != 0 ||
				ack.ArtifactFilesDeleted != 0) {
			t.Fatalf("repeat ack = %+v, want zeros", ack)
		}
	}
	if acks != 2 {
		t.Fatalf("deletion acks after repeat = %d, want 2", acks)
	}

	// Generic send can forge neither type; a misdirected ack
	// inbound is rejected visibly.
	for _, typ := range []protocol.MessageType{
		protocol.MessageEvidenceDelete, protocol.MessageEvidenceDeleted,
	} {
		if _, err := f.client.Send(ctx, client.SendParams{
			To: "maestro", Type: typ, TaskID: "task-1", Payload: order,
		}); err == nil {
			t.Fatalf("generic client send accepted %s", typ)
		}
	}
	ackPayload, _ := evidence.MarshalDeleted(evidence.Deleted{
		TaskID: "task-1", OrderEnvelopeID: "del-1",
		Scope: evidence.ScopeClientStore, CompletedAt: t0,
	})
	f.deliverFromMaestro("ack-misdirected", protocol.MessageEvidenceDeleted, "task-1", ackPayload)
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if item, ok := f.queueByID("ack-misdirected"); !ok ||
		item.State != client.StateRejected ||
		item.Reason != "evidence_deleted_misdirected" {
		t.Fatalf("misdirected ack record = %+v ok=%v", item, ok)
	}
}
