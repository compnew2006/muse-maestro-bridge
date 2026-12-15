package store

import (
	"bytes"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

func renameApproved(t *testing.T, st *Store, from, to string) RenameResult {
	t.Helper()
	req, err := st.RequestMemberRename(from, to, "maestro", "owner order: rename", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	result, err := st.ExecuteMemberRename(req.ID, "maestro", t0)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func releaseApproved(t *testing.T, st *Store, oldName string) MemberAlias {
	t.Helper()
	req, err := st.RequestMemberNameRelease(oldName, "maestro", "owner order: release", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.DecideOwnerApproval(req.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	alias, err := st.ExecuteMemberNameRelease(req.ID, "maestro", t0)
	if err != nil {
		t.Fatal(err)
	}
	return alias
}

// A rename keeps keys, roles, confirmation, tasks, review seats,
// queue, and alerts under the new name in one transaction; the
// fingerprint changes (it covers the name) and the audit entry
// links old and new. Live invites die, pending approvals naming
// the old member are superseded, and the old name stays reserved.
func TestRenamePreservesIdentityAndLiveReferences(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, reviewer := seedTeam(t, st)
	_ = reviewer

	// Live references to worker-a.
	if _, err := st.CreateTask(CreateTaskParams{
		ID: "task-1", Title: "Work", Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified",
		SideEffectClass: task.SideEffectRepeatable,
		AssignPayload:   []byte(`{"title":"Work"}`), Actor: "maestro",
	}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateTask(CreateTaskParams{
		ID: "task-2", Title: "Any", Mode: task.ModeAvailable,
		Candidates:  []string{"worker-a", "reviewer-a"},
		Sensitivity: task.SensitivityNormal, ClassificationReason: "classified",
		SideEffectClass: task.SideEffectRepeatable,
		AssignPayload:   []byte(`{"title":"Any"}`), Actor: "maestro",
	}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO review_rounds (task_id, round, result_envelope_id, executor, sensitivity, required, state, created_at)
		 VALUES ('task-1', 1, 'res-1', 'worker-a', 'normal', 1, 'open', ?)`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO review_assignments (round_id, reviewer, requested_at)
		 SELECT id, 'worker-a', ? FROM review_rounds WHERE task_id = 'task-1'`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO task_results (task_id, envelope_id, from_member, disposition, at)
		 VALUES ('task-1', 'res-1', 'worker-a', 'accepted', ?)`, nanos(t0)); err != nil {
		t.Fatal(err)
	}
	queued := sealed(t, maestro, worker.Public(), "m-queued", "task-1", t0)
	accept(t, st, queued, true, true, t0)
	if _, _, err := st.RaiseAlert("member_absent", "worker-a", "unseen", t0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestRoleChange("worker-a", protocol.RoleReviewer, false,
		"maestro", "promote later", t0); err != nil {
		t.Fatal(err)
	}
	before, _, _ := st.GetMember("worker-a")

	result := renameApproved(t, st, "worker-a", "worker-b")

	if result.Member.Name != "worker-b" || !result.Member.Confirmed {
		t.Fatalf("renamed member = %+v, want worker-b confirmed", result.Member)
	}
	if result.Member.CurrentRole != before.CurrentRole ||
		result.Member.DefaultRole != before.DefaultRole ||
		!bytes.Equal(result.Member.SigningPublicKey, before.SigningPublicKey) ||
		!bytes.Equal(result.Member.EncryptionPublicKey, before.EncryptionPublicKey) ||
		!result.Member.JoinedAt.Equal(before.JoinedAt) {
		t.Fatalf("identity/role/joined moved: before %+v after %+v", before, result.Member)
	}
	renamedIdentity, err := worker.Renamed("worker-b")
	if err != nil {
		t.Fatal(err)
	}
	if result.OldFingerprint != worker.Fingerprint() ||
		result.NewFingerprint != renamedIdentity.Fingerprint() ||
		result.OldFingerprint == result.NewFingerprint {
		t.Fatalf("fingerprints old=%s new=%s", result.OldFingerprint, result.NewFingerprint)
	}
	if result.RevokedInvites != 1 || result.SupersededApprovals != 1 {
		t.Fatalf("revoked invites=%d superseded=%d, want 1/1",
			result.RevokedInvites, result.SupersededApprovals)
	}
	if _, ok, _ := st.GetMember("worker-a"); ok {
		t.Fatal("old name still on roster")
	}
	task1, found, err := st.GetTask("task-1")
	if err != nil || !found || task1.Assignee != "worker-b" {
		t.Fatalf("task-1 assignee = %q found=%v err=%v", task1.Assignee, found, err)
	}
	task2, _, _ := st.GetTask("task-2")
	if len(task2.Candidates) != 2 || task2.Candidates[0] != "worker-b" {
		t.Fatalf("task-2 candidates = %v", task2.Candidates)
	}
	rounds, err := st.ReviewRounds("task-1")
	if err != nil || len(rounds) != 1 || rounds[0].Round.Executor != "worker-b" ||
		len(rounds[0].Assignments) != 1 || rounds[0].Assignments[0].Reviewer != "worker-b" {
		t.Fatalf("review rounds = %+v err=%v", rounds, err)
	}
	pending, err := st.PendingFor("worker-b", 10)
	if err != nil || len(pending) != 1 || pending[0].ToMember != "worker-b" ||
		pending[0].Envelope.To != "worker-a" {
		t.Fatalf("pending = %+v err=%v (wire keeps old name, routing moves)", pending, err)
	}
	alerts, _ := st.ListAlerts(true)
	foundAlert := false
	for _, a := range alerts {
		if a.Kind == "member_absent" && a.Member == "worker-b" {
			foundAlert = true
		}
	}
	if !foundAlert {
		t.Fatalf("alerts = %+v, want member_absent for worker-b", alerts)
	}
	aliases, err := st.ListAliases()
	if err != nil || len(aliases) != 1 || aliases[0].OldName != "worker-a" ||
		aliases[0].NewName != "worker-b" || aliases[0].State != AliasReserved {
		t.Fatalf("aliases = %+v err=%v", aliases, err)
	}
	entries, err := st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	linked := false
	for _, e := range entries {
		if e.Kind == "member.renamed" && strings.Contains(e.Detail, result.OldFingerprint) &&
			strings.Contains(e.Detail, result.NewFingerprint) {
			linked = true
		}
	}
	if !linked {
		t.Fatal("member.renamed audit entry does not link both fingerprints")
	}
	if err := st.VerifyAudit(); err != nil {
		t.Fatal(err)
	}
}

// Rename does not accept without owner approval, onto existing/reserved/
// invalid names, for the maestro, and for revoked members.
func TestRenameRefusals(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)

	// Pending approval does not execute.
	req, err := st.RequestMemberRename("worker-a", "worker-b", "maestro", "rename", t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecuteMemberRename(req.ID, "maestro", t0); !errors.Is(err, ErrOwnerGate) {
		t.Fatalf("pending execute err = %v, want owner gate", err)
	}
	if _, ok, _ := st.GetMember("worker-a"); !ok {
		t.Fatal("member moved without approval")
	}
	if _, err := st.ExecuteMemberRename("appr-unknown", "maestro", t0); !errors.Is(err, ErrOwnerGate) {
		t.Fatalf("unknown approval err = %v, want owner gate", err)
	}
	// Rejected approval does not execute either.
	if _, _, err := st.DecideOwnerApproval(req.ID, false, "owner", "no", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecuteMemberRename(req.ID, "maestro", t0); !errors.Is(err, ErrOwnerGate) {
		t.Fatalf("rejected execute err = %v, want owner gate", err)
	}

	for _, tc := range []struct{ from, to string }{
		{"worker-a", "reviewer-a"}, // existing
		{"worker-a", "Worker_B"},   // invalid shape
		{"worker-a", "worker-a"},   // same
		{"worker-a", "owner"},      // reserved actor name
		{"maestro", "chief"},       // maestro is pinned everywhere
		{"nobody", "somebody"},     // unknown
	} {
		if _, err := st.RequestMemberRename(tc.from, tc.to, "maestro", "rename", t0); err == nil {
			t.Errorf("rename %s -> %s accepted, want decline", tc.from, tc.to)
		}
	}
	if err := st.RevokeMember("reviewer-a", "owner", "gone", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestMemberRename("reviewer-a", "reviewer-b", "maestro", "rename", t0); !errors.Is(err, protocol.ErrRevokedMember) {
		t.Fatalf("revoked rename err = %v", err)
	}
}

// The reserved old name cannot be invited, joined, registered, or
// renamed onto; in-flight envelopes under it route to the new
// name and dedup canonically; release frees it for a fresh join.
func TestRenameReservedNameAndAliasRouting(t *testing.T) {
	st, _ := openTemp(t)
	maestro, worker, _ := seedTeam(t, st)
	renameApproved(t, st, "worker-a", "worker-b")

	if _, err := st.RequestInvite("worker-a", protocol.RoleWorker, time.Hour,
		"maestro", "join again", t0); !errors.Is(err, ErrMemberNameReserved) {
		t.Fatalf("invite reserved err = %v", err)
	}
	if _, err := st.RegisterMember(worker.Public(), "", nil, "owner", t0); !errors.Is(err, ErrMemberNameReserved) {
		t.Fatalf("register reserved err = %v", err)
	}
	if _, err := st.RequestMemberRename("reviewer-a", "worker-a", "maestro", "take name", t0); !errors.Is(err, ErrMemberNameReserved) {
		t.Fatalf("rename onto reserved err = %v", err)
	}
	joiner := mustIdentity(t, "worker-a", protocol.RoleWorker)
	_, err := st.JoinMember(protocol.JoinPayload{
		Identity: joiner.Public(), Fingerprint: joiner.Fingerprint(),
		InviteSecret: "whatever",
	}, t0)
	if err == nil {
		t.Fatal("join under reserved name accepted")
	}

	// In-flight mail FROM the old name verifies (same keys) and
	// records under the new name; redelivery dedups.
	fromOld := sealed(t, worker, maestro.Public(), "m-from-old", "task-1", t0)
	res := accept(t, st, fromOld, true, false, t0)
	if res.Duplicate {
		t.Fatal("first old-name delivery reported duplicate")
	}
	wire, _ := protocol.Encode(fromOld)
	again, err := st.AcceptEnvelope(fromOld, wire, true, false, t0)
	if err != nil || !again.Duplicate {
		t.Fatalf("redelivery duplicate=%v err=%v", again.Duplicate, err)
	}
	local, err := st.PendingFor("maestro", 10)
	if err != nil || len(local) != 1 || local[0].FromMember != "worker-b" ||
		local[0].Envelope.From != "worker-a" {
		t.Fatalf("local queue = %+v err=%v", local, err)
	}
	// In-flight mail TO the old name queues for the new name.
	toOld := sealed(t, maestro, worker.Public(), "m-to-old", "task-1", t0)
	accept(t, st, toOld, true, true, t0)
	pending, err := st.PendingFor("worker-b", 10)
	if err != nil || len(pending) != 1 || pending[0].ToMember != "worker-b" {
		t.Fatalf("pending for worker-b = %+v err=%v", pending, err)
	}
	// New-name mail works as itself.
	renamed, err := worker.Renamed("worker-b")
	if err != nil {
		t.Fatal(err)
	}
	fromNew := sealed(t, renamed, maestro.Public(), "m-from-new", "task-1", t0)
	accept(t, st, fromNew, true, false, t0)

	// Release needs its own approval; the request warns about
	// unacked old-name mail, and execution does not accept until it is
	// drained (without burning the approval).
	if n, err := st.UnackedOldNameMail("worker-a"); err != nil || n != 2 {
		t.Fatalf("unacked old-name mail = %d err=%v, want 2", n, err)
	}
	relReq, err := st.RequestMemberNameRelease("worker-a", "maestro", "second account joins", t0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(relReq.Detail, "WARNING: 2 unacked") {
		t.Fatalf("release request detail lacks drain warning: %q", relReq.Detail)
	}
	if _, err := st.ExecuteMemberNameRelease(relReq.ID, "maestro", t0); !errors.Is(err, ErrOwnerGate) {
		t.Fatalf("pending release err = %v, want owner gate", err)
	}
	if _, _, err := st.DecideOwnerApproval(relReq.ID, true, "owner", "approved", t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ExecuteMemberNameRelease(relReq.ID, "maestro", t0); err == nil ||
		!strings.Contains(err.Error(), "choosing not to release") {
		t.Fatalf("release with unacked old-name mail err = %v, want decline", err)
	}
	if _, err := st.AckQueue("maestro", []string{"m-from-old"}, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AckQueue("worker-b", []string{"m-to-old"}, t0); err != nil {
		t.Fatal(err)
	}
	if n, err := st.UnackedOldNameMail("worker-a"); err != nil || n != 0 {
		t.Fatalf("unacked after drain = %d err=%v, want 0", n, err)
	}
	alias, err := st.ExecuteMemberNameRelease(relReq.ID, "maestro", t0)
	if err != nil || alias.State != AliasReleased || alias.ReleasedAt == nil {
		t.Fatalf("released alias = %+v err=%v", alias, err)
	}
	if _, err := st.RequestMemberNameRelease("worker-a", "maestro", "again", t0); err == nil {
		t.Fatal("second release accepted")
	}
	if _, err := st.RequestInvite("worker-a", protocol.RoleWorker, time.Hour,
		"maestro", "second account", t0); err != nil {
		t.Fatalf("invite after release: %v", err)
	}
}

// Renaming back after release restores the original fingerprint;
// chained renames flatten aliases to the final name.
func TestRenameBackAndChain(t *testing.T) {
	st, _ := openTemp(t)
	_, worker, _ := seedTeam(t, st)

	renameApproved(t, st, "worker-a", "worker-b")
	renameApproved(t, st, "worker-b", "worker-c")
	resolved, via, err := st.ResolveMemberName("worker-a")
	if err != nil || !via || resolved != "worker-c" {
		t.Fatalf("resolve worker-a = %q via=%v err=%v, want worker-c", resolved, via, err)
	}
	releaseApproved(t, st, "worker-a")
	result := renameApproved(t, st, "worker-c", "worker-a")
	if result.NewFingerprint != worker.Fingerprint() {
		t.Fatalf("renamed-back fingerprint = %s, want original %s",
			result.NewFingerprint, worker.Fingerprint())
	}
	if resolved, via, _ := st.ResolveMemberName("worker-b"); !via || resolved != "worker-a" {
		t.Fatalf("resolve worker-b = %q via=%v, want worker-a", resolved, via)
	}
}

// Repair: invites and approvals bound to the NEW name die with
// the rename too — a pre-issued invite for the target name (the
// colliding invite this feature replaces) must not join anyone,
// and pending approvals naming either name are superseded.
func TestRenameRevokesNewNameInvitesAndApprovals(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	if _, err := issueInviteApproved(t, st, "worker-a", protocol.RoleWorker, time.Hour, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := issueInviteApproved(t, st, "worker-b", protocol.RoleWorker, time.Hour, t0); err != nil {
		t.Fatal(err)
	}
	pendingOld, err := st.RequestRoleChange("worker-a", protocol.RoleReviewer, false,
		"maestro", "promote later", t0)
	if err != nil {
		t.Fatal(err)
	}
	pendingNew, err := st.RequestInvite("worker-b", protocol.RoleWorker, time.Hour,
		"maestro", "another invite for the new name", t0)
	if err != nil {
		t.Fatal(err)
	}

	result := renameApproved(t, st, "worker-a", "worker-b")
	if result.RevokedInvites != 2 || result.SupersededApprovals != 2 {
		t.Fatalf("revoked invites=%d superseded=%d, want 2/2 (both names)",
			result.RevokedInvites, result.SupersededApprovals)
	}
	for _, id := range []string{pendingOld.ID, pendingNew.ID} {
		req, found, err := st.GetApproval(id)
		if err != nil || !found || req.State != ApprovalSuperseded {
			t.Fatalf("approval %s state=%q found=%v err=%v, want superseded",
				id, req.State, found, err)
		}
	}
	var live int
	if err := st.db.QueryRow(
		`SELECT COUNT(*) FROM invites WHERE member IN ('worker-a', 'worker-b')
		 AND consumed_at IS NULL AND revoked = 0`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live invites for either name = %d, want 0", live)
	}
}

// Rebase repair: member-scope effect freeze (phase 3 live state
// keyed by name) survives a rename, and a per-effect approval
// granted before the rename is superseded instead of stranded.
func TestRenameCarriesEffectFreezeAndSupersedesEffectApproval(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	contract := createEffectTask(t, st, "task-eff-rename",
		[]task.EffectType{task.EffectExternalSend})
	p := task.EffectProposal{
		ContextHandle: contract.ContextHandle, PlanRevision: 1,
		EffectType: task.EffectExternalSend, IdempotencyKey: "eff-rename-1",
		Description: "send the report", Target: "client@example.com",
	}
	out := propose(t, st, "task-eff-rename", "env-eff-rename", p)
	if out.Record.Decision != task.EffectNeedsApproval || out.Record.ApprovalID == "" {
		t.Fatalf("proposal outcome = %+v", out)
	}
	if _, _, err := st.DecideOwnerApproval(out.Record.ApprovalID, true,
		"owner", "approved", t0.Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FreezeEffects(FreezeScopeMember, "worker-a",
		"owner", "incident hold", t0.Add(12*time.Minute)); err != nil {
		t.Fatal(err)
	}

	result := renameApproved(t, st, "worker-a", "worker-b")
	if result.SupersededApprovals < 1 {
		t.Fatalf("superseded approvals = %d, want effect approval counted",
			result.SupersededApprovals)
	}
	req, found, err := st.GetApproval(out.Record.ApprovalID)
	if err != nil || !found || req.State != ApprovalSuperseded {
		t.Fatalf("effect approval state=%q found=%v err=%v, want superseded",
			req.State, found, err)
	}
	freezes, err := st.ActiveEffectFreezes()
	if err != nil {
		t.Fatal(err)
	}
	foundFreeze := false
	for _, f := range freezes {
		if f.Scope == FreezeScopeMember && f.Subject == "worker-b" {
			foundFreeze = true
		}
	}
	if !foundFreeze {
		t.Fatalf("active freezes = %+v, want member freeze carried to worker-b", freezes)
	}
	// A sensitive proposal under the new name is still frozen.
	var out2 EffectOutcome
	err = st.withTxAudited(func(tx *sql.Tx) error {
		var err error
		p2 := p
		p2.IdempotencyKey = "eff-rename-2"
		out2, err = applyEffectEventTx(tx,
			protocol.Envelope{ID: "env-eff-rename-2", From: "worker-b", TaskID: "task-eff-rename"},
			EffectEvent{Proposal: &p2}, t0.Add(13*time.Minute))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if out2.Record.Code != task.ErrCodeEffectFrozen {
		t.Fatalf("post-rename proposal = %+v, want effect_frozen", out2)
	}
}

// A stale freeze under the target name from an earlier era must
// not resurrect when an unfrozen member renames onto it.
func TestRenameDoesNotResurrectStaleFreeze(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	// worker-b era: freeze, rename away, release the name.
	if _, err := st.FreezeEffects(FreezeScopeMember, "worker-a",
		"owner", "hold", t0); err != nil {
		t.Fatal(err)
	}
	renameApproved(t, st, "worker-a", "worker-b")
	if _, err := st.UnfreezeEffects(FreezeScopeMember, "worker-b",
		"owner", "lifted", t0); err != nil {
		t.Fatal(err)
	}
	renameApproved(t, st, "worker-b", "worker-c")
	releaseApproved(t, st, "worker-a")
	// worker-a now has a stale freeze event; renaming the
	// unfrozen worker-c back onto it must stay unfrozen.
	renameApproved(t, st, "worker-c", "worker-a")
	freezes, err := st.ActiveEffectFreezes()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range freezes {
		if f.Scope == FreezeScopeMember && f.Subject == "worker-a" {
			t.Fatalf("stale freeze resurrected: %+v", freezes)
		}
	}
}

// Review repair P1-3 (PR #44): a rename moves evidence deletion
// orders and lifecycle holds with the member, so an open order
// can still be sent and acked under the new name. A blocked
// unknown-member order already sitting under the new name for
// the same task is the same person: it is dropped and the real
// order (state/envelope history) survives the move.
func TestRenameMovesEvidenceOrdersAndHold(t *testing.T) {
	st, _ := openTemp(t)
	seedTeam(t, st)
	// Open order + hold under the old name; a duplicate blocked
	// order under the rename target for the same task.
	if _, err := st.db.Exec(
		`INSERT INTO evidence_deletion_orders
		 (task_id, member, state, reason, order_envelope_id, attempts, requested_at, sent_at)
		 VALUES ('task-1', 'worker-a', 'sent', 'retention_expired', 'env-del1', 1, ?, ?),
		        ('task-1', 'worker-b', 'blocked_unknown_member', 'retention_expired', '', 0, ?, NULL),
		        ('task-2', 'worker-a', 'pending', 'owner_purge', '', 0, ?, NULL)`,
		nanos(t0), nanos(t0), nanos(t0), nanos(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO evidence_lifecycle (task_id, held_at, held_by, hold_reason)
		 VALUES ('task-1', ?, 'worker-a', 'dispute')`, nanos(t0)); err != nil {
		t.Fatal(err)
	}

	renameApproved(t, st, "worker-a", "worker-b")

	orders, err := st.EvidenceDeletionOrders("")
	if err != nil || len(orders) != 2 {
		t.Fatalf("orders after rename = %+v err=%v", orders, err)
	}
	byTask := map[string]EvidenceDeletionOrder{}
	for _, order := range orders {
		if order.Member != "worker-b" {
			t.Fatalf("order did not move with rename: %+v", order)
		}
		byTask[order.TaskID] = order
	}
	if got := byTask["task-1"]; got.State != "sent" || got.OrderEnvelopeID != "env-del1" {
		t.Fatalf("sent order after rename = %+v, want sent/env-del1 preserved", got)
	}
	if got := byTask["task-2"]; got.State != "pending" {
		t.Fatalf("pending order after rename = %+v", got)
	}
	lifecycle, found, err := st.EvidenceLifecycleFor("task-1")
	if err != nil || !found || lifecycle.HeldBy != "worker-b" {
		t.Fatalf("lifecycle after rename = %+v found=%v err=%v", lifecycle, found, err)
	}
	// The moved sent order is ackable under the new name.
	ackOrderDirect(t, st, "task-2", "worker-b", "env-del2", t0)
	orders, err = st.EvidenceDeletionOrders("task-2")
	if err != nil || len(orders) != 1 || orders[0].State != "acked" {
		t.Fatalf("task-2 order after ack = %+v err=%v", orders, err)
	}
}
