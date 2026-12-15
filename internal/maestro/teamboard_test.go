package maestro

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/store"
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
	if maestro := boardMember(t, board, "maestro"); maestro.Role != protocol.RoleMaestro ||
		maestro.Presence != teamboard.PresencePresent {
		// The maestro generated this board; it is present, never
		// absent by its own missing last-seen signal.
		t.Fatalf("maestro row = %+v, want present maestro", maestro)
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

// Truncation is counted, never silent: a member with more current
// tasks than the row cap shows the cap and an omitted count, and
// the board still validates inside the sealed-envelope budget.
func TestTeamBoardTruncationIsCounted(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	total := teamboard.MaxTasksPerMember + 3
	for i := 0; i < total; i++ {
		id := "task-many-" + string(rune('a'+i))
		if _, err := f.svc.AssignTask(ctx, assignParams(id, "worker-a", task.SideEffectRepeatable)); err != nil {
			t.Fatal(err)
		}
	}
	board, err := f.svc.TeamBoard()
	if err != nil {
		t.Fatal(err)
	}
	worker := boardMember(t, board, "worker-a")
	if len(worker.CurrentTasks) != teamboard.MaxTasksPerMember || worker.OmittedTasks != 3 {
		t.Fatalf("worker row tasks=%d omitted=%d, want %d shown + 3 omitted",
			len(worker.CurrentTasks), worker.OmittedTasks, teamboard.MaxTasksPerMember)
	}
	if board.OmittedMembers != 0 {
		t.Fatalf("omitted members = %d, want 0", board.OmittedMembers)
	}
	if _, err := teamboard.MarshalBoard(board); err != nil {
		t.Fatal(err)
	}
}

// The byte-budget trim is guaranteed and counted: a board built
// from escaping titles is shrunk until it fits one sealed
// envelope, with the removed rows in the omitted counts.
func TestTrimBoardToBudgetCountsRemovals(t *testing.T) {
	started := t0
	board := teamboard.Board{GeneratedAt: t0}
	for i := 0; i < teamboard.MaxMembers; i++ {
		member := teamboard.Member{
			Name:     "member-" + strings.Repeat("a", 40) + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			Role:     protocol.RoleWorker,
			Presence: teamboard.PresencePresent,
		}
		for j := 0; j < teamboard.MaxTasksPerMember; j++ {
			member.CurrentTasks = append(member.CurrentTasks, teamboard.CurrentTask{
				TaskID:    "task-" + string(rune('0'+j)),
				Title:     strings.Repeat("<", teamboard.MaxTitleBytes),
				State:     "running",
				StartedAt: &started,
			})
		}
		board.Members = append(board.Members, member)
	}
	if size, err := board.EncodedLen(); err != nil || size <= teamboard.MaxBoardBytes {
		t.Fatalf("pre-trim size = %d err=%v, want over budget", size, err)
	}
	if err := trimBoardToBudget(&board); err != nil {
		t.Fatal(err)
	}
	payload, err := teamboard.MarshalBoard(board)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) > teamboard.MaxBoardBytes {
		t.Fatalf("trimmed board %d bytes, budget %d", len(payload), teamboard.MaxBoardBytes)
	}
	shown, omitted := 0, board.OmittedMembers
	for _, member := range board.Members {
		shown += len(member.CurrentTasks)
		omitted += member.OmittedTasks
	}
	if omitted == 0 || shown == 0 {
		t.Fatalf("trim shown=%d omitted=%d, want both non-zero", shown, omitted)
	}
}

// A task id with spaces (allowed by task creation, outside the
// board id shape) degrades to a withheld marker instead of
// poisoning every board: the requester still gets a board, and
// the task's title and id stay off it.
func TestTeamBoardSpaceTaskIDDegradesToWithheld(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	if _, err := f.st.CreateTask(storeCreateParamsForBoardTest(), t0); err != nil {
		t.Fatal(err)
	}
	f.now = t0.Add(time.Minute)
	f.submitFrom(t, f.worker, "env-board-space", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	payload, count := boardFor(t, f, "worker-a", f.worker)
	if count != 1 {
		t.Fatalf("boards for worker-a = %d, want 1 (space id must not poison the board)", count)
	}
	board, err := teamboard.ParseBoard(payload)
	if err != nil {
		t.Fatal(err)
	}
	worker := boardMember(t, board, "worker-a")
	if len(worker.CurrentTasks) != 1 || !worker.CurrentTasks[0].Withheld ||
		worker.CurrentTasks[0].Sensitive || worker.CurrentTasks[0].Title != "" ||
		worker.CurrentTasks[0].TaskID != "" {
		t.Fatalf("worker row = %+v, want one withheld marker", worker.CurrentTasks)
	}
	for _, banned := range []string{"task with spaces", "Space Title"} {
		if strings.Contains(string(payload), banned) {
			t.Fatalf("board payload leaks %q", banned)
		}
	}
}

// A board failure is visible to the requester and the record:
// a team_board_failed note queued for the member and a
// team_board.failed audit row with the stage.
func TestTeamBoardFailureIsVisible(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	env := sealedEnv(t, f.worker, f.maestro.Public(), "env-board-fail",
		protocol.MessageTeamBoardRequest, "", teamboard.MarshalRequest(), f.now)
	f.svc.failTeamBoard(context.Background(), env, "worker-a", "build",
		errBoardTest)
	pending, err := f.st.PendingFor("worker-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	noted := false
	for _, item := range pending {
		if item.Envelope.Type == protocol.MessageEscalate {
			payload, err := item.Envelope.OpenPayload(f.worker)
			if err == nil && strings.Contains(string(payload), "team_board_failed") &&
				strings.Contains(string(payload), "ask again") {
				noted = true
			}
		}
	}
	if !noted {
		t.Fatalf("no team_board_failed note queued: %+v", pending)
	}
	entries, err := f.st.AuditEntries(0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	audited := false
	for _, entry := range entries {
		if entry.Kind == "team_board.failed" && entry.Actor == "worker-a" &&
			strings.Contains(entry.Detail, "build") {
			audited = true
		}
	}
	if !audited {
		t.Fatal("team_board.failed audit row missing")
	}
}

// Two members reusing the same request envelope id each get their
// own board: the answer key is scoped to the requester.
func TestTeamBoardSameEnvelopeIDTwoMembers(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	f.submitFrom(t, f.worker, "env-board-same", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	f.submitFrom(t, f.reviewer, "env-board-same", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	if _, count := boardFor(t, f, "worker-a", f.worker); count != 1 {
		t.Fatalf("worker boards = %d, want 1", count)
	}
	if _, count := boardFor(t, f, "reviewer-a", f.reviewer); count != 1 {
		t.Fatalf("reviewer boards = %d, want 1 (same envelope id must not swallow it)", count)
	}
}

// A seated reviewer shows as reviewing, not free: after the
// executor submits, the board carries the task on the executor's
// row (awaiting_review) and on the reviewer's row as a reviewing
// seat. The sensitive marker rule covers reviewing rows too.
func TestTeamBoardSeatedReviewerShowsReviewing(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	ctx := context.Background()
	if _, err := f.svc.AssignTask(ctx, assignParams("task-review", "worker-a", task.SideEffectRepeatable)); err != nil {
		t.Fatal(err)
	}
	f.submitFrom(t, f.worker, "env-acc-review", protocol.MessageTaskAccept,
		"task-review", []byte(`{"accepted":true,"plan_revision":1}`))
	f.now = t0.Add(3 * time.Minute)
	f.submitFrom(t, f.worker, "env-res-review", protocol.MessageTaskResult,
		"task-review", []byte(`{"outcome":"done","evidence":"ran it","open_risks":[],"plan_revision":1,"context_handle":"ctx-task-review","verification":[{"kind":"execution_receipt","detail":"ran it"}]}`))
	board, err := f.svc.TeamBoard()
	if err != nil {
		t.Fatal(err)
	}
	reviewer := boardMember(t, board, "reviewer-a")
	if len(reviewer.CurrentTasks) != 1 || !reviewer.CurrentTasks[0].Reviewing ||
		reviewer.CurrentTasks[0].TaskID != "task-review" ||
		reviewer.CurrentTasks[0].State != "awaiting_review" ||
		reviewer.CurrentTasks[0].StartedAt == nil {
		t.Fatalf("reviewer row = %+v, want one reviewing seat", reviewer.CurrentTasks)
	}
	worker := boardMember(t, board, "worker-a")
	if len(worker.CurrentTasks) != 1 || worker.CurrentTasks[0].Reviewing ||
		worker.CurrentTasks[0].State != "awaiting_review" {
		t.Fatalf("worker row = %+v, want executor row awaiting_review", worker.CurrentTasks)
	}
	// Sensitive reviewing rows keep the marker rule.
	secret := boardTaskRow(storeTaskForBoardTest(), true, &f.now)
	if !secret.Sensitive || !secret.Reviewing || secret.Title != "" || secret.TaskID != "" {
		t.Fatalf("sensitive reviewing row = %+v, want marker only", secret)
	}
}

// Coalescing: a second distinct request inside the answer
// interval gets a visible rate-limit note and no second board;
// after the interval a fresh ask is answered again. A duplicate
// of the original request still re-offers (covered above).
func TestTeamBoardCoalescingRateLimit(t *testing.T) {
	f := newFixture(t, Config{})
	f.registerDirect(t)
	f.submitFrom(t, f.worker, "env-board-first", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	if _, count := boardFor(t, f, "worker-a", f.worker); count != 1 {
		t.Fatalf("boards after first ask = %d, want 1", count)
	}
	f.now = t0.Add(5 * time.Second)
	f.submitFrom(t, f.worker, "env-board-second", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	if _, count := boardFor(t, f, "worker-a", f.worker); count != 1 {
		t.Fatalf("boards after repeat ask inside interval = %d, want still 1", count)
	}
	pending, err := f.st.PendingFor("worker-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	noted := false
	for _, item := range pending {
		if item.Envelope.Type == protocol.MessageEscalate {
			payload, err := item.Envelope.OpenPayload(f.worker)
			if err == nil && strings.Contains(string(payload), "team_board_rate_limited") {
				noted = true
			}
		}
	}
	if !noted {
		t.Fatal("no team_board_rate_limited note for repeat ask")
	}
	f.now = t0.Add(teamBoardAnswerInterval + time.Second)
	f.submitFrom(t, f.worker, "env-board-third", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	if _, count := boardFor(t, f, "worker-a", f.worker); count != 2 {
		t.Fatalf("boards after interval = %d, want 2", count)
	}
}

var errBoardTest = errors.New("board test failure")

// storeCreateParamsForBoardTest is a task whose id carries spaces:
// task creation allows it, the board id shape does not.
func storeCreateParamsForBoardTest() store.CreateTaskParams {
	return store.CreateTaskParams{
		ID: "task with spaces", Title: "Space Title",
		Mode: task.ModeNamed, Assignee: "worker-a",
		Sensitivity: task.SensitivityNormal, ClassificationReason: "routine",
		SideEffectClass: task.SideEffectRepeatable,
		AssignPayload:   []byte(`{"title":"Space Title"}`),
		Actor:           "maestro",
	}
}

func storeTaskForBoardTest() store.Task {
	return store.Task{
		ID: "secret-task", Title: "Secret Title",
		State: store.TaskAwaitingReview, Assignee: "worker-a",
		Sensitivity: task.SensitivitySensitive,
	}
}
