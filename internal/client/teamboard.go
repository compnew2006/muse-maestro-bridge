package client

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/teamboard"
)

// Team board (owner order 2026-12-15, ADR-0016): a confirmed
// member asks the maestro who is on the team and what each member
// is currently working on. The request is one small sealed
// envelope; the board comes back sealed to this member only and
// is stored locally (done on arrival, payload kept) so it
// never wakes the agent for a second turn; the agent reads it
// with LatestTeamBoard. Sensitive tasks show as a plain
// sensitive marker; results and evidence never appear.

// RequestTeamBoard sends a team.board_request to the maestro.
// The board answer arrives through the normal poll/serve path as
// a team.board envelope in the queue; LatestTeamBoard reads the
// newest one received. idempotencyKey makes a retry safe: the
// same key queues no second request (and the maestro answers a
// duplicate request by re-offering the original board).
func (c *Client) RequestTeamBoard(ctx context.Context, idempotencyKey string) (SendResult, error) {
	return c.Send(ctx, SendParams{
		To: c.maestroName, Type: protocol.MessageTeamBoardRequest,
		Scope: protocol.ScopePrivate, Payload: teamboard.MarshalRequest(),
		IdempotencyKey: idempotencyKey,
	})
}

// TeamBoardFreshWindow is how young the newest received board
// may be before a coalesced request is skipped: asking again
// seconds later would rebuild the same snapshot at the maestro
// and wake nobody usefully. The maestro coalesces at the same
// interval, so the two ends agree.
const TeamBoardFreshWindow = 30 * time.Second

// RequestTeamBoardIfStale asks for a fresh board unless the
// newest one already received was generated within maxAge
// (TeamBoardFreshWindow when maxAge <= 0). It reports whether a
// request was actually queued, so callers never claim a fresh
// board was requested when the held one was fresh enough. An
// explicit `client team` still always asks (RequestTeamBoard);
// this is for repeated status looks.
func (c *Client) RequestTeamBoardIfStale(ctx context.Context, maxAge time.Duration) (bool, error) {
	if maxAge <= 0 {
		maxAge = TeamBoardFreshWindow
	}
	board, _, found, err := c.LatestTeamBoard()
	if err != nil {
		return false, err
	}
	// A generated_at slightly in the future is clock skew on a
	// fresh board; far in the future it must not coalesce asks
	// forever, so the window bounds both sides.
	if age := c.now().UTC().Sub(board.GeneratedAt); found && age < maxAge && age > -maxAge {
		return false, nil
	}
	if _, err := c.RequestTeamBoard(ctx, ""); err != nil {
		return false, err
	}
	return true, nil
}

// LatestTeamBoard returns the newest team.board this client has
// received, and when it arrived. found=false means no board has
// arrived yet — request one with RequestTeamBoard (`client
// team`) and poll. The board is a snapshot at its generated_at;
// request again for a fresher one.
func (c *Client) LatestTeamBoard() (board teamboard.Board, receivedAt time.Time, found bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var payload []byte
	var received int64
	err = c.db.QueryRow(`SELECT payload, received_at FROM inbound
		WHERE type = ? AND payload IS NOT NULL AND state != ?
		ORDER BY seq DESC LIMIT 1`,
		string(protocol.MessageTeamBoard), StateRejected).Scan(&payload, &received)
	if errors.Is(err, sql.ErrNoRows) {
		return teamboard.Board{}, time.Time{}, false, nil
	}
	if err != nil {
		return teamboard.Board{}, time.Time{}, false, err
	}
	board, err = teamboard.ParseBoard(payload)
	if err != nil {
		return teamboard.Board{}, time.Time{}, false,
			fmt.Errorf("client: stored team.board does not parse: %w", err)
	}
	return board, time.Unix(0, received).UTC(), true, nil
}
