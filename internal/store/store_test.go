package store

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wakilmesh/internal/protocol"

	_ "modernc.org/sqlite"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

// issueInviteApproved runs the Task 9 invite gate: request,
// owner approval, one-shot issue.
func issueInviteApproved(t *testing.T, st *Store, member string, role protocol.Role, ttl time.Duration, now time.Time) (protocol.IssuedInvite, error) {
	t.Helper()
	req, err := st.RequestInvite(member, role, ttl, "maestro", "test invite", now)
	if err != nil {
		return protocol.IssuedInvite{}, err
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", now); err != nil {
		return protocol.IssuedInvite{}, err
	}
	return st.IssueApprovedInvite(req.ID, "maestro", now)
}

func changeRoleApproved(t *testing.T, st *Store, member string, role protocol.Role, reason string) {
	t.Helper()
	req, err := st.RequestRoleChange(member, role, false, "maestro", reason, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecuteRoleChange(req.ID, "maestro", t0); err != nil {
		t.Fatal(err)
	}
}

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "maestro.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func mustIdentity(t *testing.T, name string, role protocol.Role) *protocol.Identity {
	t.Helper()
	id, err := protocol.GenerateIdentity(name, role)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// seedTeam registers maestro + worker-a + reviewer-a, all confirmed.
func seedTeam(t *testing.T, st *Store) (maestro, worker, reviewer *protocol.Identity) {
	return seedTeamAt(t, st, t0)
}

func seedTeamAt(t *testing.T, st *Store, at time.Time) (maestro, worker, reviewer *protocol.Identity) {
	t.Helper()
	maestro = mustIdentity(t, "maestro", protocol.RoleMaestro)
	worker = mustIdentity(t, "worker-a", protocol.RoleWorker)
	reviewer = mustIdentity(t, "reviewer-a", protocol.RoleReviewer)
	for _, id := range []*protocol.Identity{maestro, worker, reviewer} {
		if _, err := st.RegisterMember(id.Public(), protocol.CurrentSkillVersion, []string{"go"}, "owner", at); err != nil {
			t.Fatal(err)
		}
		if err := st.ConfirmFingerprint(id.Member(), id.Fingerprint(), "owner", at); err != nil {
			t.Fatal(err)
		}
	}
	return maestro, worker, reviewer
}

func sealed(t *testing.T, from *protocol.Identity, to protocol.PublicIdentity, id, task string, at time.Time) protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: id, IdempotencyKey: id, From: from.Member(), To: to.Member,
		Type: protocol.MessageTaskAssign, TaskID: task, Scope: protocol.ScopePairwise,
		Payload: []byte(`{"work":"x"}`), SentAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Seal(from, to); err != nil {
		t.Fatal(err)
	}
	return env
}

func accept(t *testing.T, st *Store, env protocol.Envelope, queue, relay bool, at time.Time) AcceptResult {
	t.Helper()
	wire, err := protocol.Encode(env)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.AcceptEnvelope(env, wire, queue, relay, at)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRosterRegisterConfirmRoleChangeLoggedAndRevoke(t *testing.T) {
	st, _ := openTemp(t)
	worker := mustIdentity(t, "worker-a", protocol.RoleWorker)
	member, err := st.RegisterMember(worker.Public(), "skill-1", []string{"go"}, "owner", t0)
	if err != nil {
		t.Fatal(err)
	}
	if member.Confirmed || member.CurrentRole != protocol.RoleWorker || member.DefaultRole != protocol.RoleWorker {
		t.Fatalf("new member should be pending confirmation: %+v", member)
	}
	// Idempotent re-register with identical keys.
	if _, err := st.RegisterMember(worker.Public(), "skill-1", nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	// Different keys under the same name are not accepted.
	other := mustIdentity(t, "worker-a", protocol.RoleWorker)
	if _, err := st.RegisterMember(other.Public(), "", nil, "owner", t0); err == nil {
		t.Fatal("silent key replacement accepted")
	}
	// Wrong fingerprint does not confirm.
	if err := st.ConfirmFingerprint("worker-a", "AAAA-BBBB", "owner", t0); err == nil {
		t.Fatal("wrong fingerprint confirmed")
	}
	if err := st.ConfirmFingerprint("worker-a", worker.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	// Role change needs a reason, owner approval, and is logged.
	if _, err := st.RequestRoleChange("worker-a", protocol.RoleReviewer, false, "maestro", "", t0); err == nil {
		t.Fatal("role change without reason accepted")
	}
	changeRoleApproved(t, st, "worker-a", protocol.RoleReviewer, "review load")
	got, ok, err := st.GetMember("worker-a")
	if err != nil || !ok {
		t.Fatalf("get member: ok=%v err=%v", ok, err)
	}
	if got.CurrentRole != protocol.RoleReviewer || got.DefaultRole != protocol.RoleWorker || !got.Confirmed {
		t.Fatalf("role change wrong: %+v", got)
	}
	entries, err := st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var sawRole, sawConfirm, sawReject bool
	for _, e := range entries {
		switch e.Kind {
		case "role.changed":
			sawRole = strings.Contains(e.Detail, "review load") &&
				strings.Contains(e.Detail, `"from":"worker"`) &&
				strings.Contains(e.Detail, `"to":"reviewer"`)
		case "fingerprint.confirmed":
			sawConfirm = true
		case "fingerprint.rejected":
			sawReject = true
		}
	}
	if !sawRole || !sawConfirm || !sawReject {
		t.Fatalf("audit missing events: role=%v confirm=%v reject=%v", sawRole, sawConfirm, sawReject)
	}
	// Revoke: identity refused afterwards, others unaffected.
	if err := st.RevokeMember("worker-a", "owner", "left team", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RegisterMember(worker.Public(), "", nil, "owner", t0); !errors.Is(err, protocol.ErrRevokedMember) {
		t.Fatalf("revoked re-register: %v", err)
	}
}

func TestInviteLifecycleHashOnlyAndAtomicRedeem(t *testing.T) {
	st, path := openTemp(t)
	issued, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	// Reissue revokes the previous invite for that member only.
	issued2, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemInvite(issued.Secret, t0); !errors.Is(err, protocol.ErrInviteRevoked) {
		t.Fatalf("superseded invite redeem: %v", err)
	}
	// Concurrent redemption succeeds exactly once.
	var wg sync.WaitGroup
	successes := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.RedeemInvite(issued2.Secret, t0)
			successes <- err
		}()
	}
	wg.Wait()
	close(successes)
	won := 0
	for err := range successes {
		if err == nil {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("invite redeemed %d times, want exactly 1", won)
	}
	if _, err := st.RedeemInvite(issued2.Secret, t0); !errors.Is(err, protocol.ErrInviteUsed) {
		t.Fatalf("reuse: %v", err)
	}
	// Expiry is exclusive.
	issued3, err := issueInviteApproved(t, st, "worker-b", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RedeemInvite(issued3.Secret, t0.Add(time.Hour)); !errors.Is(err, protocol.ErrInviteExpired) {
		t.Fatalf("expired redeem: %v", err)
	}
	if _, err := issueInviteApproved(t, st, "worker-c", protocol.RoleWorker, 25*time.Hour, t0); err == nil {
		t.Fatal("invite ttl over 24h accepted")
	}
	// The secret never rests in the database file.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{issued.Secret, issued2.Secret, issued3.Secret} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("invite secret found in database file")
		}
	}
}

func TestQueueSurvivesRestartAndRedeliversInOrder(t *testing.T) {
	st, path := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	for i, id := range []string{"m-1", "m-2", "m-3"} {
		accept(t, st, sealed(t, maestro, worker.Public(), id, "task-1", t0.Add(time.Duration(i)*time.Second)), true, true, t0)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	pending, err := st2.PendingFor("worker-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 3 {
		t.Fatalf("want 3 pending after restart, got %d", len(pending))
	}
	for i, want := range []string{"m-1", "m-2", "m-3"} {
		if pending[i].Envelope.ID != want {
			t.Fatalf("pending[%d]=%s want %s (order)", i, pending[i].Envelope.ID, want)
		}
	}
	// Ack removes from pending; another member cannot ack worker-a's mail.
	if n, err := st2.AckQueue("reviewer-a", []string{"m-1"}, t0); err != nil || n != 0 {
		t.Fatalf("foreign ack: n=%d err=%v", n, err)
	}
	if n, err := st2.AckQueue("worker-a", []string{"m-1", "m-2"}, t0); err != nil || n != 2 {
		t.Fatalf("ack: n=%d err=%v", n, err)
	}
	pending, _ = st2.PendingFor("worker-a", 10)
	if len(pending) != 1 || pending[0].Envelope.ID != "m-3" {
		t.Fatalf("pending after ack: %+v", pending)
	}
	depths, total, err := st2.QueueDepths()
	if err != nil || total != 1 || depths["worker-a"] != 1 {
		t.Fatalf("depths: %v total=%d err=%v", depths, total, err)
	}
}

func TestAcceptRejectsForeignUnsignedRevokedAndConflicts(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)

	foreign := mustIdentity(t, "outsider", protocol.RoleWorker)
	env := sealed(t, foreign, worker.Public(), "f-1", "task-1", t0)
	wire, _ := protocol.Encode(env)
	if _, err := st.AcceptEnvelope(env, wire, true, true, t0); !errors.Is(err, protocol.ErrUnknownMember) {
		t.Fatalf("foreign sender: %v", err)
	}
	// Unsigned.
	unsigned, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "u-1", IdempotencyKey: "u-1", From: "maestro", To: "worker-a",
		Type: protocol.MessageTaskAssign, TaskID: "task-1", Scope: protocol.ScopePairwise,
		Payload: []byte("x"), SentAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	wire, _ = protocol.Encode(unsigned)
	if _, err := st.AcceptEnvelope(unsigned, wire, true, true, t0); !errors.Is(err, protocol.ErrUnsigned) {
		t.Fatalf("unsigned: %v", err)
	}
	// Duplicate identical delivery: reported, not re-queued.
	good := sealed(t, maestro, worker.Public(), "g-1", "task-1", t0)
	accept(t, st, good, true, true, t0)
	res := accept(t, st, good, true, true, t0)
	if !res.Duplicate {
		t.Fatal("identical redelivery not reported as duplicate")
	}
	if pending, _ := st.PendingFor("worker-a", 10); len(pending) != 1 {
		t.Fatalf("duplicate re-queued: %d pending", len(pending))
	}
	// Same idempotency key, different content: conflict.
	conflict := sealed(t, maestro, worker.Public(), "g-2", "task-2", t0)
	conflict.IdempotencyKey = "g-1"
	if err := conflict.Sign(maestro); err != nil {
		t.Fatal(err)
	}
	wire, _ = protocol.Encode(conflict)
	if _, err := st.AcceptEnvelope(conflict, wire, true, true, t0); !errors.Is(err, protocol.ErrIdempotencyConflict) {
		t.Fatalf("idempotency conflict: %v", err)
	}
	// Unknown recipient rejected.
	toGhost := sealed(t, maestro, mustIdentity(t, "ghost", protocol.RoleWorker).Public(), "g-3", "task-1", t0)
	wire, _ = protocol.Encode(toGhost)
	if _, err := st.AcceptEnvelope(toGhost, wire, true, true, t0); err == nil {
		t.Fatal("mail to unknown recipient queued")
	}
	// Revoked sender rejected.
	if err := st.RevokeMember("worker-a", "owner", "test", t0); err != nil {
		t.Fatal(err)
	}
	fromWorker := sealed(t, worker, maestro.Public(), "w-1", "task-1", t0)
	wire, _ = protocol.Encode(fromWorker)
	if _, err := st.AcceptEnvelope(fromWorker, wire, true, false, t0); !errors.Is(err, protocol.ErrRevokedMember) {
		t.Fatalf("revoked sender: %v", err)
	}
	// Every rejection above is in the audit log.
	entries, err := st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	rejected := 0
	for _, e := range entries {
		if e.Kind == "message.rejected" {
			rejected++
		}
	}
	if rejected < 4 {
		t.Fatalf("want >=4 audited rejections, got %d", rejected)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

func TestAuditAppendOnlyHashChainAndAnchor(t *testing.T) {
	st, path := openTemp(t)
	seedTeam(t, st)
	if _, err := st.AppendAudit("maestro", "decision.test", "task-1", map[string]any{"why": "x"}, t0); err != nil {
		t.Fatal(err)
	}
	head, err := st.AuditHead()
	if err != nil {
		t.Fatal(err)
	}
	if head.Seq == 0 || len(head.Hash) != 64 {
		t.Fatalf("bad head: %+v", head)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
	if err := st.VerifyAnchor(head); err != nil {
		t.Fatal(err)
	}
	bad := head
	bad.Hash = strings.Repeat("0", 64)
	if err := st.VerifyAnchor(bad); err == nil {
		t.Fatal("wrong anchor verified")
	}
	// Secret-looking detail keys are not accepted.
	if _, err := st.AppendAudit("maestro", "x", "y", map[string]any{"invite_secret": "abc"}, t0); err == nil {
		t.Fatal("secret detail accepted into audit")
	}
	// Direct SQL update/delete on audit is blocked by triggers.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`UPDATE audit SET detail='{}' WHERE seq=1`); err == nil {
		t.Fatal("direct audit UPDATE succeeded")
	}
	if _, err := raw.Exec(`DELETE FROM audit WHERE seq=1`); err == nil {
		t.Fatal("direct audit DELETE succeeded")
	}
	// An outside sender with file write who drops the trigger and edits a
	// row is caught by the hash chain.
	if _, err := raw.Exec(`DROP TRIGGER audit_no_update`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE audit SET detail='{"why":"forged"}' WHERE kind='decision.test'`); err != nil {
		t.Fatal(err)
	}
	if err := st.VerifyAudit(); err == nil {
		t.Fatal("tampered audit chain verified")
	}
	if err := st.VerifyAnchor(head); err == nil {
		t.Fatal("tampered chain verified against anchor")
	}
}

func TestBackupRestoreToCleanDirectory(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	accept(t, st, sealed(t, maestro, worker.Public(), "m-1", "task-1", t0), true, true, t0)
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	manifest, err := st.Backup(backupPath, t0)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Members != 3 || manifest.QueuePending != 1 || manifest.AuditAnchor.Seq == 0 {
		t.Fatalf("manifest: %+v", manifest)
	}
	if info, err := os.Stat(backupPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("backup permissions: %v %v", info, err)
	}
	// Restore into a clean directory and verify roster+queue+audit.
	destDir := filepath.Join(t.TempDir(), "restored")
	restoredManifest, err := RestoreBackup(backupPath, destDir)
	if err != nil {
		t.Fatal(err)
	}
	if restoredManifest.SHA256 != manifest.SHA256 {
		t.Fatal("manifest hash changed across restore")
	}
	st2, err := Open(filepath.Join(destDir, "maestro.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	members, err := st2.ListMembers()
	if err != nil || len(members) != 3 {
		t.Fatalf("restored members: %d %v", len(members), err)
	}
	pending, err := st2.PendingFor("worker-a", 10)
	if err != nil || len(pending) != 1 || pending[0].Envelope.ID != "m-1" {
		t.Fatalf("restored queue: %+v %v", pending, err)
	}
	if err := st2.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
	if err := st2.VerifyAnchor(manifest.AuditAnchor); err != nil {
		t.Fatal(err)
	}
	// Restore keeps the existing file instead of overwriting an existing database.
	if _, err := RestoreBackup(backupPath, destDir); err == nil {
		t.Fatal("restore overwrote an existing database")
	}
	// A tampered backup file fails manifest verification.
	raw, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 0xff
	tampered := filepath.Join(t.TempDir(), "tampered.db")
	if err := os.WriteFile(tampered, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	manifestRaw, err := os.ReadFile(backupPath + ".manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tampered+".manifest.json", manifestRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreBackup(tampered, filepath.Join(t.TempDir(), "x")); err == nil {
		t.Fatal("tampered backup restored")
	}
}

func TestRetentionDeletesOnlyExpired(t *testing.T) {
	st, _ := openTemp(t)
	old := t0.Add(-30 * 24 * time.Hour)
	maestro, worker, _ := seedTeamAt(t, st, old)
	// Old acked non-task mail (deletable), old pending mail
	// (never deleted), recent acked mail (kept). Task mail is
	// evidence and exempt (TestRetentionNeverDeletesTaskEvidence).
	accept(t, st, sealedTyped(t, maestro, worker.Public(), "old-acked", protocol.MessageHeartbeat, "", protocol.ScopePairwise, `{}`, old), true, true, old)
	accept(t, st, sealedTyped(t, maestro, worker.Public(), "old-pending", protocol.MessageHeartbeat, "", protocol.ScopePairwise, `{}`, old), true, true, old)
	if _, err := st.AckQueue("worker-a", []string{"old-acked"}, old); err != nil {
		t.Fatal(err)
	}
	accept(t, st, sealedTyped(t, maestro, worker.Public(), "new-acked", protocol.MessageHeartbeat, "", protocol.ScopePairwise, `{}`, t0), true, true, t0)
	if _, err := st.AckQueue("worker-a", []string{"new-acked"}, t0); err != nil {
		t.Fatal(err)
	}
	// Zero policy deletes nothing (retention is an owner decision).
	res, err := st.ApplyRetention(RetentionPolicy{}, "owner", t0)
	if err != nil {
		t.Fatal(err)
	}
	if res.QueueDeleted != 0 || res.AuditDeleted != 0 {
		t.Fatalf("zero retention deleted: %+v", res)
	}
	res, err = st.ApplyRetention(RetentionPolicy{
		AckedQueue: 7 * 24 * time.Hour,
		Audit:      7 * 24 * time.Hour,
	}, "owner", t0)
	if err != nil {
		t.Fatal(err)
	}
	if res.QueueDeleted != 1 {
		t.Fatalf("want 1 expired acked deleted, got %+v", res)
	}
	pending, _ := st.PendingFor("worker-a", 10)
	if len(pending) != 1 || pending[0].Envelope.ID != "old-pending" {
		t.Fatalf("pending mail must survive retention: %+v", pending)
	}
	// Audit prefix before the cutoff is gone, chain still verifies
	// from the checkpoint, and the deletion itself is audited.
	if res.AuditDeleted == 0 || res.Checkpoint == nil {
		t.Fatalf("audit retention: %+v", res)
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
	if err := st.VerifyAnchor(*res.Checkpoint); err != nil {
		t.Fatal(err)
	}
	entries, _ := st.AuditEntries(0, 100)
	found := false
	for _, e := range entries {
		if e.Kind == "retention.applied" {
			found = true
		}
		if e.At.Before(t0.Add(-7 * 24 * time.Hour)) {
			t.Fatalf("expired audit entry survived: seq %d at %s", e.Seq, e.At)
		}
	}
	if !found {
		t.Fatal("retention deletion not audited")
	}
}

func TestAlertsDedupClearAndAck(t *testing.T) {
	st, _ := openTemp(t)
	alert, raised, err := st.RaiseAlert("member_absent", "worker-a", "no heartbeat", t0, time.Hour)
	if err != nil || !raised {
		t.Fatalf("raise: %+v %v %v", alert, raised, err)
	}
	_, raised, err = st.RaiseAlert("member_absent", "worker-a", "still absent", t0.Add(time.Minute), time.Hour)
	if err != nil || raised {
		t.Fatalf("duplicate alert inside renotify window: raised=%v err=%v", raised, err)
	}
	_, raised, err = st.RaiseAlert("member_absent", "worker-a", "still absent", t0.Add(2*time.Hour), time.Hour)
	if err != nil || !raised {
		t.Fatalf("renotify after window: raised=%v err=%v", raised, err)
	}
	if n, err := st.ClearAlerts("member_absent", "worker-a", t0.Add(3*time.Hour)); err != nil || n != 2 {
		t.Fatalf("clear: n=%d err=%v", n, err)
	}
	unacked, err := st.ListAlerts(true)
	if err != nil || len(unacked) != 0 {
		t.Fatalf("unacked after clear: %v %v", unacked, err)
	}
}

func TestRotationResetsConfirmation(t *testing.T) {
	st, _ := openTemp(t)
	_, worker, _ := seedTeam(t, st)
	fresh, stmt, err := protocol.RotateIdentity(worker, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyRotation(stmt, "maestro", t0); err != nil {
		t.Fatal(err)
	}
	got, _, _ := st.GetMember("worker-a")
	if got.Confirmed {
		t.Fatal("rotation kept owner confirmation for new keys")
	}
	if got.Fingerprint != fresh.Fingerprint() {
		t.Fatal("rotation did not install new keys")
	}
	// A forged rotation (not signed by the old key) is not accepted.
	_, forged, err := protocol.RotateIdentity(fresh, t0)
	if err != nil {
		t.Fatal(err)
	}
	forged.Signature[0] ^= 0xff
	if err := st.ApplyRotation(forged, "maestro", t0); err == nil {
		t.Fatal("forged rotation applied")
	}
}

func TestInviteAndRegisterRejectMailboxIncompatibleNames(t *testing.T) {
	st, _ := openTemp(t)
	for _, name := range []string{"Worker_A", "worker.a", "-worker", strings.Repeat("a", 65)} {
		if _, err := issueInviteApproved(t, st, name, protocol.RoleWorker, time.Hour, t0); err == nil {
			t.Fatalf("invite issued for mailbox-incompatible name %q", name)
		}
	}
	worker := mustIdentity(t, "worker-a", protocol.RoleWorker)
	pub := worker.Public()
	pub.Member = "Worker_A"
	if _, err := st.RegisterMember(pub, "skill-1", nil, "owner", t0); err == nil {
		t.Fatal("mailbox-incompatible member registered")
	}
	if _, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0); err != nil {
		t.Fatalf("valid invite not accepted: %v", err)
	}
}

func TestMarkForwardFailedIsTerminalVisibleAndAuditedOnce(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	res := accept(t, st, sealed(t, maestro, worker.Public(), "m-1", "task-1", t0), true, true, t0)
	if unforwarded, err := st.Unforwarded(10); err != nil || len(unforwarded) != 1 {
		t.Fatalf("unforwarded before failure: %d %v", len(unforwarded), err)
	}
	if err := st.MarkForwardFailed(res.QueueSeq, "boom", t0); err != nil {
		t.Fatal(err)
	}
	// Terminal: a second mark neither retries nor re-audits.
	if err := st.MarkForwardFailed(res.QueueSeq, "boom again", t0); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingFor("worker-a", 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("failed mail must stay visible in pending: %d %v", len(pending), err)
	}
	if pending[0].Status != QueueFailed || pending[0].Attempts != 1 || pending[0].LastError != "boom" {
		t.Fatalf("failed item: %+v", pending[0])
	}
	if unforwarded, err := st.Unforwarded(10); err != nil || len(unforwarded) != 0 {
		t.Fatalf("failed mail still unforwarded: %d %v", len(unforwarded), err)
	}
	if redeliverable, err := st.RedeliverableFor("worker-a", 10); err != nil || len(redeliverable) != 0 {
		t.Fatalf("failed mail still redeliverable: %d %v", len(redeliverable), err)
	}
	entries, err := st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	failures := 0
	for _, e := range entries {
		if e.Kind == "message.forward_failed" {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("forward_failed audited %d times, want exactly 1", failures)
	}
	// A recipient ack is proof of receipt and still drains it.
	if n, err := st.AckQueue("worker-a", []string{"m-1"}, t0); err != nil || n != 1 {
		t.Fatalf("ack of failed item: n=%d err=%v", n, err)
	}
	if pending, _ := st.PendingFor("worker-a", 10); len(pending) != 0 {
		t.Fatalf("acked failed mail still pending: %+v", pending)
	}
}
