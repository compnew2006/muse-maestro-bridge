package maestro

import (
	"context"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
	"wakilmesh/internal/teamboard"
)

// boardFor returns the team.board payload queued for member,
// opened with the member's identity, plus how many board
// envelopes are queued for them.
func boardFor(t *testing.T, f *fixture, member string, identity *protocol.Identity) ([]byte, int) {
	t.Helper()
	pending, err := f.st.PendingFor(member, 100)
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	count := 0
	for _, item := range pending {
		if item.Envelope.Type != protocol.MessageTeamBoard {
			continue
		}
		count++
		opened, err := item.Envelope.OpenPayload(identity)
		if err != nil {
			t.Fatalf("board for %s does not open: %v", member, err)
		}
		payload = opened
	}
	return payload, count
}

func boardMember(t *testing.T, board teamboard.Board, name string) teamboard.Member {
	t.Helper()
	for _, member := range board.Members {
		if member.Name == name {
			return member
		}
	}
	t.Fatalf("board row for %s missing in %+v", name, board.Members)
	return teamboard.Member{}
}

// A confirmed member sees the team: names, roles, presence, and
// each teammate's current task (title, state, start). A sensitive
// task shows only as a sensitive marker — its title, id,
// classification reason, and sensitive actions never reach the
// payload, and neither do results, evidence, or fingerprints.
func TestTeamBoardMemberSeesTeammateCurrentTask(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	// reviewer-a is running a normal task.
	params := assignParams("task-pricing", "reviewer-a", task.SideEffectRepeatable)
	params.Assign.Title = "Review pricing formulas"
	if _, err := f.svc.AssignTask(ctx, params); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(2 * time.Minute)
	f.submitFrom(t, f.reviewer, "env-acc-pricing", protocol.MessageTaskAccept,
		"task-pricing", []byte(`{"accepted":true,"plan_revision":1}`))

	// worker-a holds a sensitive task at the owner gate.
	secret := assignParams("secret-task-pay-supplier", "worker-a", task.SideEffectNeverAutoRetry)
	secret.Assign.Title = "SECRET-TITLE pay the supplier"
	secret.Assign.ClassificationReason = "SECRET-REASON money leaves"
	secret.Assign.SensitiveActions = []task.SensitiveAction{task.SensitiveMoney}
	if _, err := f.svc.AssignTask(ctx, secret); err != nil {
		t.Fatal(err)
	}

	f.now = t0.Add(5 * time.Minute)
	f.submitFrom(t, f.worker, "env-board-1", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())

	payload, count := boardFor(t, f, "worker-a", f.worker)
	if count != 1 {
		t.Fatalf("board envelopes for worker-a = %d, want 1", count)
	}
	board, err := teamboard.ParseBoard(payload)
	if err != nil {
		t.Fatal(err)
	}
	reviewer := boardMember(t, board, "reviewer-a")
	if reviewer.Role != protocol.RoleReviewer || reviewer.Presence != teamboard.PresencePresent {
		t.Fatalf("reviewer row = %+v, want present reviewer", reviewer)
	}
	if len(reviewer.CurrentTasks) != 1 {
		t.Fatalf("reviewer current tasks = %+v, want 1", reviewer.CurrentTasks)
	}
	current := reviewer.CurrentTasks[0]
	if current.TaskID != "task-pricing" || current.Title != "Review pricing formulas" ||
		current.State != "running" || current.Sensitive {
		t.Fatalf("reviewer current task = %+v", current)
	}
	if current.StartedAt == nil || !current.StartedAt.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("started_at = %v, want accept time %v", current.StartedAt, t0.Add(2*time.Minute))
	}
	worker := boardMember(t, board, "worker-a")
	if len(worker.CurrentTasks) != 1 || !worker.CurrentTasks[0].Sensitive ||
		worker.CurrentTasks[0].Title != "" || worker.CurrentTasks[0].TaskID != "" ||
		worker.CurrentTasks[0].State != "awaiting_owner_approval" {
		t.Fatalf("worker sensitive row = %+v, want marker only", worker.CurrentTasks)
	}
	if maestro := boardMember(t, board, "maestro"); maestro.Role != protocol.RoleMaestro {
		t.Fatalf("maestro row = %+v", maestro)
	}
	// Nothing sensitive, and no results/evidence/keys, in the bytes.
	for _, banned := range []string{
		"SECRET-TITLE", "secret-task-pay-supplier", "SECRET-REASON",
		"money", "result", "evidence", "fingerprint",
		f.worker.Fingerprint(), f.reviewer.Fingerprint(), f.maestro.Fingerprint(),
	} {
		if strings.Contains(string(payload), banned) {
			t.Fatalf("board payload leaks %q: %s", banned, payload)
		}
	}

	// A duplicate request re-offers the original answer: no
	// second board queues, in the store or the mailbox.
	inboxBefore := f.mailbox.inboxCount("worker-a")
	dup := sealedEnv(t, f.worker, f.maestro.Public(), "env-board-1",
		protocol.MessageTeamBoardRequest, "", teamboard.MarshalRequest(), f.now)
	// submitFrom sealed the original with the same id/key/content
	// shape but a fresh seal; resubmit the recorded envelope
	// itself for a true duplicate delivery.
	pending, err := f.st.LocalPendingFor("maestro", 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range pending {
		if item.Envelope.ID == "env-board-1" {
			dup = item.Envelope
			found = true
		}
	}
	if !found {
		t.Fatal("recorded board request not found in maestro local queue")
	}
	result, err := f.svc.Submit(ctx, dup)
	if err != nil || !result.Duplicate {
		t.Fatalf("duplicate request = %+v err=%v", result, err)
	}
	if _, count := boardFor(t, f, "worker-a", f.worker); count != 1 {
		t.Fatalf("board envelopes after duplicate = %d, want 1", count)
	}
	if got := f.mailbox.inboxCount("worker-a"); got != inboxBefore {
		t.Fatalf("worker mailbox after duplicate = %d, want %d", got, inboxBefore)
	}
}

// Only confirmed, non-revoked members get a board. An unconfirmed
// member gets a clear refusal note and an audit record; a revoked
// member's request is not accepted at the gate at all.
func TestTeamBoardRefusedForUnconfirmedAndRevoked(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	pendingID := mustIdentity(t, "pending-a", protocol.RoleWorker)
	if _, err := f.st.RegisterMember(pendingID.Public(), protocol.CurrentSkillVersion, nil, "owner", t0); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, pendingID, "env-board-pending", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	if _, count := boardFor(t, f, "pending-a", pendingID); count != 0 {
		t.Fatalf("unconfirmed member got %d boards, want 0", count)
	}
	// The refusal is visible: a note to the member and an audit row.
	pending, err := f.st.PendingFor("pending-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	noted := false
	for _, item := range pending {
		if item.Envelope.Type == protocol.MessageEscalate {
			payload, err := item.Envelope.OpenPayload(pendingID)
			if err == nil && strings.Contains(string(payload), "team_board_refused") {
				noted = true
			}
		}
	}
	if !noted {
		t.Fatalf("unconfirmed member got no team_board_refused note: %+v", pending)
	}
	entries, err := f.st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	audited := false
	for _, entry := range entries {
		if entry.Kind == "team_board.refused" && entry.Actor == "pending-a" {
			audited = true
		}
	}
	if !audited {
		t.Fatal("team_board.refused audit row missing")
	}
	// Pending members do not appear on the board either.
	board, err := f.svc.TeamBoard()
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range board.Members {
		if member.Name == "pending-a" {
			t.Fatal("pending member appears on the board")
		}
	}

	// Revoked: the request is not accepted, and no board queues.
	if err := f.st.RevokeMember("reviewer-a", "owner", "test", f.now); err != nil {
		t.Fatal(err)
	}
	revokedReq := sealedEnv(t, f.reviewer, f.maestro.Public(), "env-board-revoked",
		protocol.MessageTeamBoardRequest, "", teamboard.MarshalRequest(), f.now)
	if _, err := f.svc.Submit(ctx, revokedReq); err == nil {
		t.Fatal("revoked member board request accepted")
	}
	if _, count := boardFor(t, f, "reviewer-a", f.reviewer); count != 0 {
		t.Fatalf("revoked member got %d boards, want 0", count)
	}
	board, err = f.svc.TeamBoard()
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range board.Members {
		if member.Name == "reviewer-a" {
			t.Fatal("revoked member appears on the board")
		}
	}
}

// Direction and shape are enforced at the maestro gate: a member
// cannot originate a board, a request cannot go to another
// member, a malformed request is not accepted, and generic send
// cannot carry either type.
func TestTeamBoardDirectionAndShapeEnforced(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()

	forged := sealedEnv(t, f.worker, f.reviewer.Public(), "env-board-forged",
		protocol.MessageTeamBoard, "",
		[]byte(`{"generated_at":"2026-12-15T10:00:00Z","members":[]}`), f.now)
	if _, err := f.svc.Submit(ctx, forged); err == nil {
		t.Fatal("member-originated team.board accepted")
	}
	toPeer := sealedEnv(t, f.worker, f.reviewer.Public(), "env-board-peer",
		protocol.MessageTeamBoardRequest, "", teamboard.MarshalRequest(), f.now)
	if _, err := f.svc.Submit(ctx, toPeer); err == nil {
		t.Fatal("team.board_request to another member accepted")
	}
	malformed := sealedEnv(t, f.worker, f.maestro.Public(), "env-board-bad",
		protocol.MessageTeamBoardRequest, "", []byte(`{"member":"reviewer-a"}`), f.now)
	if _, err := f.svc.Submit(ctx, malformed); err == nil {
		t.Fatal("malformed team.board_request accepted")
	}
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageTeamBoard,
		"", protocol.ScopePrivate, "",
		[]byte(`{"generated_at":"2026-12-15T10:00:00Z","members":[]}`)); err == nil {
		t.Fatal("generic send carried team.board")
	}
	if _, _, err := f.svc.SendAsMaestro(ctx, "worker-a", protocol.MessageTeamBoardRequest,
		"", protocol.ScopePrivate, "", teamboard.MarshalRequest()); err == nil {
		t.Fatal("generic send carried team.board_request")
	}
}
