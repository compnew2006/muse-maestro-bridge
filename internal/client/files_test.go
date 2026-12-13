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

// Full Task 10 loop against the real maestro service: worker
// uploads an artifact (manifest → allocated version → chunks),
// maestro holds it complete but not canonical, explicit accept
// makes it canonical, worker requests it back and the distribution
// assembles hash-verified under the files root with one wake.
func TestArtifactUploadAcceptRequestAssemble(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, nil)
	st, err := store.Open(filepath.Join(t.TempDir(), "maestro.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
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
	defer stopPoll()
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
