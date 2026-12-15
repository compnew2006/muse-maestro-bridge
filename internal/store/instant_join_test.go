package store

import (
	"errors"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
)

func issueInstantInvite(t *testing.T, st *Store, member string, role protocol.Role, expected string, now time.Time) protocol.IssuedInvite {
	t.Helper()
	req, err := st.RequestInviteWithOptions(member, role, time.Hour,
		InviteOptions{Instant: true},
		"maestro", "instant join test", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", now); err != nil {
		t.Fatal(err)
	}
	issued, err := st.IssueApprovedInvite(req.ID, "maestro", now)
	if err != nil {
		t.Fatal(err)
	}
	if expected != "" {
		if err := st.ExpectInstantFingerprint(member, expected, "maestro", now); err != nil {
			t.Fatal(err)
		}
	}
	return issued
}

func joinPayload(id *protocol.Identity, secret string) protocol.JoinPayload {
	return protocol.JoinPayload{
		Identity: id.Public(), Fingerprint: id.Fingerprint(),
		SkillVersion: protocol.CurrentSkillVersion, InviteSecret: secret,
	}
}

// Instant join with a recorded expected fingerprint matching the
// announcement confirms in the join transaction itself.
func TestInstantJoinAutoConfirmsOnFingerprintMatch(t *testing.T) {
	st, _ := openTemp(t)
	id := mustIdentity(t, "worker-new", protocol.RoleWorker)
	issued := issueInstantInvite(t, st, "worker-new", protocol.RoleWorker, "", t0)
	// The member replies with its fingerprint in the owner's chat;
	// the maestro records it before the join.
	if err := st.ExpectInstantFingerprint("worker-new", id.Fingerprint(), "owner", t0); err != nil {
		t.Fatal(err)
	}
	member, err := st.JoinMember(joinPayload(id, issued.Secret), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !member.Confirmed {
		t.Fatal("instant join with matching fingerprint not auto-confirmed")
	}
}

// A recorded expectation that does not match does not accept the join
// visibly and does not consume the invite.
func TestInstantJoinRefusesFingerprintMismatch(t *testing.T) {
	st, _ := openTemp(t)
	id := mustIdentity(t, "worker-new", protocol.RoleWorker)
	other := mustIdentity(t, "worker-new", protocol.RoleWorker)
	issued := issueInstantInvite(t, st, "worker-new", protocol.RoleWorker, other.Fingerprint(), t0)
	if _, err := st.JoinMember(joinPayload(id, issued.Secret), t0.Add(time.Minute)); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("mismatch join err = %v, want ErrJoinRejected", err)
	}
	if _, ok, err := st.GetMember("worker-new"); err != nil || ok {
		t.Fatalf("mismatched member registered: ok=%v err=%v", ok, err)
	}
	// Invite not consumed: correcting the expectation lets the
	// same invite join and auto-confirm.
	if err := st.ExpectInstantFingerprint("worker-new", id.Fingerprint(), "owner", t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	member, err := st.JoinMember(joinPayload(id, issued.Secret), t0.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if !member.Confirmed {
		t.Fatal("corrected instant join not auto-confirmed")
	}
}

// Instant invite without a recorded expectation joins pending —
// never auto-confirmed on the announcement alone.
func TestInstantJoinWithoutExpectationStaysPending(t *testing.T) {
	st, _ := openTemp(t)
	id := mustIdentity(t, "reviewer-new", protocol.RoleReviewer)
	issued := issueInstantInvite(t, st, "reviewer-new", protocol.RoleReviewer, "", t0)
	member, err := st.JoinMember(joinPayload(id, issued.Secret), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if member.Confirmed {
		t.Fatal("instant join without recorded expectation auto-confirmed")
	}
}

// Expired and consumed instant invites decline like any invite, and
// recording an expectation with no live instant invite does not accept.
func TestInstantJoinExpiredConsumedAndNoInvite(t *testing.T) {
	st, _ := openTemp(t)
	id := mustIdentity(t, "worker-new", protocol.RoleWorker)
	issued := issueInstantInvite(t, st, "worker-new", protocol.RoleWorker, id.Fingerprint(), t0)
	if _, err := st.JoinMember(joinPayload(id, issued.Secret), t0.Add(2*time.Hour)); !errors.Is(err, protocol.ErrInviteExpired) {
		t.Fatalf("expired instant join err = %v, want ErrInviteExpired", err)
	}
	if err := st.ExpectInstantFingerprint("worker-new", id.Fingerprint(), "owner", t0.Add(2*time.Hour)); !errors.Is(err, protocol.ErrInviteExpired) {
		t.Fatalf("expect on expired invite err = %v, want ErrInviteExpired", err)
	}

	st2, _ := openTemp(t)
	issued2 := issueInstantInvite(t, st2, "worker-new", protocol.RoleWorker, id.Fingerprint(), t0)
	if _, err := st2.JoinMember(joinPayload(id, issued2.Secret), t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st2.JoinMember(joinPayload(id, issued2.Secret), t0.Add(2*time.Minute)); !errors.Is(err, protocol.ErrInviteUsed) {
		t.Fatalf("consumed instant join err = %v, want ErrInviteUsed", err)
	}
	if err := st2.ExpectInstantFingerprint("nobody", id.Fingerprint(), "owner", t0); !errors.Is(err, ErrJoinRejected) {
		t.Fatalf("expect with no invite err = %v, want ErrJoinRejected", err)
	}
}

// A v14 database with a live ordinary invite migrates to v15 with
// the invite non-instant and no expectation: never retro-confirmed.
func TestInstantJoinV14InviteMigratesPending(t *testing.T) {
	st, path := openTemp(t)
	id := mustIdentity(t, "worker-new", protocol.RoleWorker)
	issued, err := issueInviteApproved(t, st, "worker-new", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`ALTER TABLE invites DROP COLUMN instant`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`ALTER TABLE invites DROP COLUMN expected_fingerprint`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE meta SET value = '14' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	member, err := reopened.JoinMember(joinPayload(id, issued.Secret), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if member.Confirmed {
		t.Fatal("migrated v14 invite auto-confirmed")
	}
}
