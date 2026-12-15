package main

import (
	"fmt"
	"time"

	"wakilmesh/internal/maestro"
)

// Team board CLI (owner order 2026-12-15, ADR-0016): `maestro
// team` prints the same board a confirmed member receives when
// they ask — names, roles, presence, and each member's current
// task, with sensitive tasks shown as a plain sensitive marker.
// It reads only the store, like `maestro presence`.

func (c *cliEnv) cmdTeam(args []string) error {
	fs := c.flags("team")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	board, err := maestro.BuildTeamBoard(st, maestro.Config{}, time.Now().UTC())
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "team board generated %s (confirmed members; sensitive tasks show no title or id)\n",
		board.GeneratedAt.Format(time.RFC3339))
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
