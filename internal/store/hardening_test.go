package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"muse-maestro-bridge/internal/protocol"
	"muse-maestro-bridge/internal/task"
)

func TestStaleSkillBlockedFromSensitiveWorkAndReview(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	if err := st.TouchMember("worker-a", "muse-bridge/1.7.0", nil, t0); err != nil {
		t.Fatal(err)
	}
	_, err := st.CreateTask(CreateTaskParams{
		ID: "sens-stale", Title: "s", Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: task.SensitivitySensitive, ClassificationReason: "listed",
		SideEffectClass: task.SideEffectRepeatable, AssignPayload: []byte(`{"title":"s"}`), Actor: "maestro",
	}, t0)
	if !errors.Is(err, ErrStaleSkill) {
		t.Fatalf("sensitive to stale err=%v want ErrStaleSkill", err)
	}
	// Normal work still flows to a stale member.
	normal := createTaskSens(t, st, "normal-stale", "worker-a", task.SensitivityNormal)
	_ = normal
	// Sensitive review seat: current worker, stale reviewer.
	if err := st.TouchMember("worker-a", protocol.CurrentSkillVersion, nil, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchMember("reviewer-a", "muse-bridge/1.7.0", nil, t0); err != nil {
		t.Fatal(err)
	}
	sens := createTaskSens(t, st, "sens-review", "worker-a", task.SensitivitySensitive)
	_ = sens
	runToResult(t, st, "sens-review", "worker-a", "env-res-sens-review", t0)
	if _, err := st.OpenReview("sens-review", []string{"reviewer-a", "reviewer-a"}, "maestro", t0); err == nil ||
		!strings.Contains(err.Error(), "stale skill") {
		t.Fatalf("stale reviewer seat err=%v", err)
	}
	eligible, err := st.EligibleReviewers("sens-review")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range eligible {
		if name == "reviewer-a" {
			t.Fatal("stale reviewer listed eligible for sensitive review")
		}
	}
}

func TestRevokedInviteRejectedAndAudited(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	issued, err := issueInviteApproved(t, st, "worker-b", protocol.RoleWorker, time.Hour, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeInvite("worker-b", "owner", "  ", t0); err == nil {
		t.Fatal("invite revocation without a reason accepted")
	}
	revoked, err := st.RevokeInvite("worker-b", "owner", "suspected leak", t0)
	if err != nil || !revoked {
		t.Fatalf("revoke=%v err=%v", revoked, err)
	}
	if _, err := st.RedeemInvite(issued.Secret, t0); !errors.Is(err, protocol.ErrInviteRevoked) {
		t.Fatalf("redeem revoked err=%v", err)
	}
	entries, err := st.AuditEntries(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Kind == "invite.revoked" && e.Subject == "worker-b" {
			found = true
			if !strings.Contains(e.Detail, `"reason":"suspected leak"`) {
				t.Fatalf("invite.revoked audit detail lacks reason: %s", e.Detail)
			}
		}
		if strings.Contains(e.Detail, issued.Secret) {
			t.Fatal("invite secret in audit")
		}
	}
	if !found {
		t.Fatal("invite.revoked audit missing")
	}
}

func TestOperatingLimitsPersistAndEnforce(t *testing.T) {
	st, path := openTemp(t)
	seedTeam(t, st)
	limits := DefaultOperatingLimits()
	limits.MaxMembers = 2
	limits.MaxActiveTasks = 1
	limits.MaxQueuedPerMember = 1
	limits.MaxInvitesPerHour = 1
	if err := st.SetOperatingLimits(limits, "owner", t0); err != nil {
		t.Fatal(err)
	}
	extra := mustIdentity(t, "worker-b", protocol.RoleWorker)
	if _, err := st.RegisterMember(extra.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("member quota err=%v", err)
	}
	createTaskSens(t, st, "quota-1", "worker-a", task.SensitivityNormal)
	_, err := st.CreateTask(CreateTaskParams{
		ID: "quota-2", Title: "q2", Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "routine",
		SideEffectClass: task.SideEffectRepeatable, AssignPayload: []byte(`{"title":"q2"}`), Actor: "maestro",
	}, t0)
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("task quota err=%v", err)
	}
	if _, err := issueInviteApproved(t, st, "worker-b", protocol.RoleWorker, time.Hour, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := issueInviteApproved(t, st, "worker-c", protocol.RoleWorker, time.Hour, t0); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("invite quota err=%v", err)
	}
	// Persisted across reopen.
	st.Close()
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.OperatingLimits()
	if err != nil || got.MaxActiveTasks != 1 || got.MaxMembers != 2 {
		t.Fatalf("persisted limits=%+v err=%v", got, err)
	}
}

func TestQueueQuotaRejectsButDuplicateAndOverridePass(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, reviewer := seedTeam(t, st)
	limits := DefaultOperatingLimits()
	limits.MaxQueuedPerMember = 1
	if err := st.SetOperatingLimits(limits, "owner", t0); err != nil {
		t.Fatal(err)
	}
	env1 := sealed(t, worker, reviewer.Public(), "q-1", "task-1", t0)
	accept(t, st, env1, true, true, t0)
	env2 := sealed(t, worker, reviewer.Public(), "q-2", "task-1", t0)
	wire, _ := protocol.Encode(env2)
	if _, err := st.AcceptEnvelope(env2, wire, true, true, t0); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("queue quota err=%v", err)
	}
	// Duplicate of the queued one is still a duplicate, not quota.
	res := accept(t, st, env1, true, true, t0)
	if !res.Duplicate {
		t.Fatal("duplicate under full queue not reported duplicate")
	}
	// Owner override bypasses the queue quota: stopping work must
	// never be blocked by a full queue.
	override, err := protocol.NewEnvelope(protocol.EnvelopeParams{
		ID: "ov-1", IdempotencyKey: "ov-1", From: "maestro", To: "reviewer-a",
		Type: protocol.MessageOwnerOverride, TaskID: "task-1", Scope: protocol.ScopePairwise,
		Payload: []byte(`{"action":"pause"}`), SentAt: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := override.Seal(maestro, reviewer.Public()); err != nil {
		t.Fatal(err)
	}
	accept(t, st, override, true, true, t0)
}
