package client_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/client"
	"muse-maestro-bridge/internal/files"
	"muse-maestro-bridge/internal/maestro"
	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/store"
)

// setupArtifactLoop joins worker-a to a real maestro service
// polling the fake mailbox, for the Task 10 file tests.
func setupArtifactLoop(t *testing.T) (*fixture, *store.Store) {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t, nil)
	st, err := store.Open(filepath.Join(t.TempDir(), "maestro.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if _, err := st.RegisterMember(f.maestro.Public(), "skill-1", nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("maestro", f.maestro.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	f.mailbox.seedInvite("maestro", "mailbox-invite-maestro")
	maestroToken, err := maestro.JoinMailbox(ctx, f.server.URL, "maestro", "mailbox-invite-maestro", nil)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := maestro.NewService(st, f.maestro,
		&maestro.MailboxClient{BaseURL: f.server.URL, Member: "maestro", Token: maestroToken},
		maestro.Config{Now: func() time.Time { return f.now }}, nil)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	f.mailbox.seedInvite("worker-a", "mailbox-invite-worker")
	if err := f.client.JoinMailbox(ctx, "mailbox-invite-worker"); err != nil {
		t.Fatal(err)
	}
	if err := f.client.Join(ctx, issued.Secret); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PollMailbox(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmFingerprint("worker-a", f.client.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}

	// Maestro daemon stand-in: poll until the test ends.
	pollCtx, stopPoll := context.WithCancel(ctx)
	t.Cleanup(stopPoll)
	go func() {
		for {
			select {
			case <-pollCtx.Done():
				return
			default:
			}
			_, _ = svc.PollMailbox(pollCtx)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return f, st
}

// Full Task 10 loop against the real maestro service: worker
// uploads an artifact (manifest → allocated version → chunks),
// maestro holds it complete but not canonical, explicit accept
// makes it canonical, worker requests it back and the distribution
// assembles hash-verified under the files root with one wake.
func TestArtifactUploadAcceptRequestAssemble(t *testing.T) {
	ctx := context.Background()
	f, st := setupArtifactLoop(t)

	data := bytes.Repeat([]byte("deliverable-body-"), 4000) // multi-chunk
	notice, err := f.client.UploadArtifact(ctx, "art-report", "reports/final.md", 0, "",
		data, "upload-1", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if notice.Version != 1 || notice.Conflict {
		t.Fatalf("upload notice: %+v", notice)
	}
	// Wait for the maestro record to show complete.
	deadline := time.Now().Add(10 * time.Second)
	for {
		art, found, err := st.GetArtifact("art-report")
		if err == nil && found && len(art.Versions) == 1 &&
			art.Versions[0].State == store.ArtifactComplete {
			if art.CanonicalVersion != 0 {
				t.Fatal("complete version became canonical without accept")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("artifact never completed: %+v err=%v", art, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Request before accept: refused visibly, no bytes move.
	if _, err := f.client.RequestArtifact(ctx, "art-report", 0, "req-early"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if received, err := f.client.ReceivedArtifacts(); err != nil || len(received) != 0 {
		t.Fatalf("pre-canonical distribution arrived: %+v err=%v", received, err)
	}
	// Accept → canonical; request → distribution assembles.
	if err := st.AcceptArtifactVersion("art-report", 1, "maestro", "reviewed", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.RequestArtifact(ctx, "art-report", 0, "req-1"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		if _, err := f.client.PollOnce(ctx); err != nil {
			t.Fatal(err)
		}
		received, err := f.client.ReceivedArtifacts()
		if err == nil && len(received) == 1 && received[0].State == "complete" {
			got, err := os.ReadFile(received[0].Path)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatalf("assembled file: err=%v equal=%v", err, bytes.Equal(got, data))
			}
			if !strings.Contains(received[0].Path, filepath.Join("files", "art-report", "v1", "reports", "final.md")) {
				t.Fatalf("assembled path: %q", received[0].Path)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("distribution never assembled: %+v err=%v", received, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Exactly one wake for the whole distribution (plus the
	// request-refused notice): claim until empty and count
	// artifact_received summaries.
	receivedWakes := 0
	for {
		item, err := f.client.ClaimNext()
		if err != nil {
			t.Fatal(err)
		}
		if item == nil {
			break
		}
		if strings.Contains(string(item.Payload), "artifact_received") {
			receivedWakes++
		}
		if err := f.client.Done(item.EnvelopeID); err != nil {
			t.Fatal(err)
		}
	}
	if receivedWakes != 1 {
		t.Fatalf("artifact_received wakes = %d, want 1", receivedWakes)
	}

	// Forbidden and oversize uploads are refused before sealing.
	if _, err := f.client.UploadArtifact(ctx, "art-x", "run.sh", 0, "",
		[]byte("echo hi"), "upload-bad", time.Second); err == nil {
		t.Fatal("forbidden type uploaded")
	}
	if _, err := f.client.UploadArtifact(ctx, "art-x", "../escape.txt", 0, "",
		[]byte("x"), "upload-bad2", time.Second); err == nil {
		t.Fatal("traversal name uploaded")
	}
	if _, err := f.client.UploadArtifact(ctx, "art-x", "big.bin", 0, "",
		make([]byte, files.MaxTransferBytes+1), "upload-bad3", time.Second); err == nil {
		t.Fatal("oversize uploaded")
	}
	_ = client.StatePending // keep client import if helpers change
}

// Regression: a re-upload with the same idempotency prefix must
// resume after the allocation notice was already consumed (marked
// done) — e.g. the first attempt died between allocation and
// chunks, or the agent claimed the notice itself. The manifest
// re-send dedups locally and never reaches the maestro again, so
// the consumed notice is the only record of the allocated version.
func TestArtifactReuploadResumesAfterAllocationNoticeConsumed(t *testing.T) {
	ctx := context.Background()
	f, st := setupArtifactLoop(t)
	data := bytes.Repeat([]byte("resume-body-"), 4000) // multi-chunk

	// First attempt: manifest only, then the allocation notice is
	// claimed and done outside UploadArtifact (consumed).
	manifest, _, err := files.Split("art-resume", "reports/resume.md", 0, data)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := files.MarshalManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: f.client.MaestroName(), Type: protocol.MessageFileManifest,
		Payload: payload, IdempotencyKey: "upload-resume:manifest",
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	consumed := false
	for !consumed {
		if _, err := f.client.PollOnce(ctx); err != nil {
			t.Fatal(err)
		}
		for {
			item, err := f.client.ClaimNext()
			if err != nil {
				t.Fatal(err)
			}
			if item == nil {
				break
			}
			if strings.Contains(string(item.Payload), "artifact_allocated") {
				consumed = true
			}
			if err := f.client.Done(item.EnvelopeID); err != nil {
				t.Fatal(err)
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("allocation notice never arrived")
		}
		if !consumed {
			time.Sleep(50 * time.Millisecond)
		}
	}

	// Retry with the same prefix: resumes at the allocated
	// version, sends the chunks, completes — no second version.
	notice, err := f.client.UploadArtifact(ctx, "art-resume", "reports/resume.md", 0, "",
		data, "upload-resume", 5*time.Second)
	if err != nil {
		t.Fatalf("re-upload after consumed allocation notice: %v", err)
	}
	if notice.Version != 1 {
		t.Fatalf("resumed notice: %+v", notice)
	}
	// A further identical re-upload (allocation and completion
	// notices both consumed by now) also resumes instead of
	// timing out, and still allocates nothing new.
	notice, err = f.client.UploadArtifact(ctx, "art-resume", "reports/resume.md", 0, "",
		data, "upload-resume", 5*time.Second)
	if err != nil {
		t.Fatalf("second re-upload: %v", err)
	}
	if notice.Version != 1 || notice.State != store.ArtifactComplete {
		t.Fatalf("second re-upload notice: %+v", notice)
	}
	art, found, err := st.GetArtifact("art-resume")
	if err != nil || !found || len(art.Versions) != 1 ||
		art.Versions[0].State != store.ArtifactComplete {
		t.Fatalf("maestro artifact after resumes: %+v found=%v err=%v", art, found, err)
	}
}
