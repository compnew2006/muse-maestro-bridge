package main

import (
	"fmt"
	"time"
)

// Team board CLI (owner order 2026-12-15, ADR-0016): `client
// team` asks the maestro for the team board — names, roles,
// presence, and each member's current task — and prints the
// newest board already received, if any. The fresh answer arrives
// through the normal poll/serve path and is stored locally
// without waking the agent; run `client team --show` after a
// poll to read it.

func (c *cliEnv) cmdTeam(args []string) error {
	fs := c.flags("team")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	tokenPath := c.tokenFileFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	show := fs.Bool("show", false, "only print the newest board already received, do not ask again")
	idempotencyKey := fs.String("idempotency-key", "", "retry-safe idempotency key (same key = no second request)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cl, err := c.openPaths(*dbPath, *identityPath, *tokenPath, *mailboxURL)
	if err != nil {
		return err
	}
	defer cl.Close()
	if !*show {
		result, err := cl.RequestTeamBoard(c.ctx, *idempotencyKey)
		if err != nil {
			return err
		}
		state := "queued"
		if result.Sent {
			state = "sent"
		}
		if result.Duplicate {
			state += " (duplicate, already queued)"
		}
		fmt.Fprintf(c.stdout, "%s %s team.board_request to %s\n", state, result.Envelope.ID, result.Envelope.To)
		fmt.Fprintln(c.stdout, "the board comes back as a team.board message stored locally (it does not wake you); poll (or let serve run), then `client team --show`")
	}
	board, receivedAt, found, err := cl.LatestTeamBoard()
	if err != nil {
		return err
	}
	if !found {
		fmt.Fprintln(c.stdout, "no team board received yet")
		return nil
	}
	fmt.Fprintf(c.stdout, "team board generated %s, received %s\n",
		board.GeneratedAt.Format(time.RFC3339), receivedAt.Format(time.RFC3339))
	for _, member := range board.Members {
		fmt.Fprintf(c.stdout, "%s role=%s presence=%s\n", member.Name, member.Role, member.Presence)
		if len(member.CurrentTasks) == 0 {
			fmt.Fprintln(c.stdout, "  current task: none")
			continue
		}
		for _, current := range member.CurrentTasks {
			started := "unknown"
			if current.StartedAt != nil {
				started = current.StartedAt.Format(time.RFC3339)
			}
			if current.Sensitive {
				fmt.Fprintf(c.stdout, "  current task: sensitive work (details stay with the member) state=%s started=%s\n",
					current.State, started)
				continue
			}
			fmt.Fprintf(c.stdout, "  current task: %s %q state=%s started=%s\n",
				current.TaskID, current.Title, current.State, started)
		}
	}
	return nil
}
