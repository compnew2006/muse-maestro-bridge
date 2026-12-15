package client_test

import (
	"context"
	"testing"
	"time"

	"wakilmesh/internal/client"
	"wakilmesh/internal/protocol"
	"wakilmesh/internal/teamboard"
)

// Team board direction at the member end: a member asks the
// maestro only, never originates a board, and a board arriving
// from the maestro queues for the agent and is readable as the
// latest board. A malformed board, or a request addressed to a
// member, is rejected visibly.
func TestTeamBoardClientDirectionAndLatest(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	if _, _, found, err := f.client.LatestTeamBoard(); err != nil || found {
		t.Fatalf("latest board before any request: found=%v err=%v", found, err)
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTeamBoard,
		Payload: []byte(`{"generated_at":"2026-12-15T10:00:00Z","members":[]}`),
	}); err == nil {
		t.Fatal("member-originated team.board sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "reviewer-b", Type: protocol.MessageTeamBoardRequest,
		Payload: teamboard.MarshalRequest(),
	}); err == nil {
		t.Fatal("team.board_request to another member sent")
	}
	if _, err := f.client.Send(ctx, client.SendParams{
		To: "maestro", Type: protocol.MessageTeamBoardRequest,
		Payload: []byte(`{"member":"reviewer-b"}`),
	}); err == nil {
		t.Fatal("malformed team.board_request sent")
	}
	result, err := f.client.RequestTeamBoard(ctx, "board-req-1")
	if err != nil {
		t.Fatalf("RequestTeamBoard: %v", err)
	}
	if result.Envelope.Type != protocol.MessageTeamBoardRequest ||
		result.Envelope.To != "maestro" {
		t.Fatalf("request envelope = %+v", result.Envelope)
	}
	again, err := f.client.RequestTeamBoard(ctx, "board-req-1")
	if err != nil || !again.Duplicate {
		t.Fatalf("duplicate request = %+v err=%v", again, err)
	}

	started := t0.Add(-time.Hour)
	payload, err := teamboard.MarshalBoard(teamboard.Board{
		GeneratedAt: t0,
		Members: []teamboard.Member{
			{Name: "worker-a", Role: protocol.RoleWorker, Presence: teamboard.PresencePresent},
			{Name: "reviewer-b", Role: protocol.RoleReviewer, Presence: teamboard.PresencePresent,
				CurrentTasks: []teamboard.CurrentTask{
					{TaskID: "task-1", Title: "Review pricing", State: "running", StartedAt: &started},
					{State: "running", StartedAt: &started, Sensitive: true},
				}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.deliverFromMaestro("board-good", protocol.MessageTeamBoard, "", payload)
	f.deliverFromMaestro("board-bad", protocol.MessageTeamBoard, "",
		[]byte(`{"generated_at":"2026-12-15T10:00:00Z","members":[{"name":"x"}]}`))
	f.deliverFromMaestro("board-request-misdirected", protocol.MessageTeamBoardRequest, "",
		teamboard.MarshalRequest())
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	good, ok := f.queueByID("board-good")
	if !ok || good.State != client.StateDone {
		// Stored done: a board answers the member's own request
		// and must not wake the agent for a second turn.
		t.Fatalf("valid team.board not stored done: %+v ok=%v", good, ok)
	}
	bad, ok := f.queueByID("board-bad")
	if !ok || bad.State != client.StateRejected {
		t.Fatalf("malformed team.board not visibly rejected: %+v ok=%v", bad, ok)
	}
	misdirected, ok := f.queueByID("board-request-misdirected")
	if !ok || misdirected.State != client.StateRejected {
		t.Fatalf("misdirected team.board_request not rejected: %+v ok=%v", misdirected, ok)
	}

	board, _, found, err := f.client.LatestTeamBoard()
	if err != nil || !found {
		t.Fatalf("latest board: found=%v err=%v", found, err)
	}
	if len(board.Members) != 2 || board.Members[1].Name != "reviewer-b" ||
		len(board.Members[1].CurrentTasks) != 2 ||
		board.Members[1].CurrentTasks[0].Title != "Review pricing" ||
		!board.Members[1].CurrentTasks[1].Sensitive {
		t.Fatalf("latest board = %+v", board)
	}
}

// Coalescing at the member end: no board yet -> ask; a board
// seconds old -> do not re-ask; once it ages past the window ->
// ask again. The boolean is honest about which happened.
func TestRequestTeamBoardIfStaleCoalesces(t *testing.T) {
	f := newFixture(t, nil)
	f.join()
	ctx := context.Background()

	requested, err := f.client.RequestTeamBoardIfStale(ctx, 0)
	if err != nil || !requested {
		t.Fatalf("first ask requested=%v err=%v, want true", requested, err)
	}
	payload, err := teamboard.MarshalBoard(teamboard.Board{
		GeneratedAt: t0,
		Members: []teamboard.Member{
			{Name: "worker-a", Role: protocol.RoleWorker, Presence: teamboard.PresencePresent},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.deliverFromMaestro("board-fresh", protocol.MessageTeamBoard, "", payload)
	if _, err := f.client.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Board generated at t0, clock at t0: fresh enough, no re-ask.
	requested, err = f.client.RequestTeamBoardIfStale(ctx, 0)
	if err != nil || requested {
		t.Fatalf("fresh board ask requested=%v err=%v, want false (coalesced)", requested, err)
	}
	f.now = t0.Add(client.TeamBoardFreshWindow + time.Second)
	requested, err = f.client.RequestTeamBoardIfStale(ctx, 0)
	if err != nil || !requested {
		t.Fatalf("stale board ask requested=%v err=%v, want true", requested, err)
	}
}
