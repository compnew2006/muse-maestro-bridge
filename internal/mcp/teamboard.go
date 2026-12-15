package bridgemcp

import (
	"fmt"
	"time"

	"wakilmesh/internal/teamboard"
)

// Team board rows in team_status (ADR-0016), shared by the member
// and maestro scopes so both describe the team the same way,
// including what the board omitted and review seats.

func boardTaskStatuses(member teamboard.Member) []CurrentTaskStatus {
	var tasks []CurrentTaskStatus
	for _, current := range member.CurrentTasks {
		line := CurrentTaskStatus{
			TaskID: current.TaskID, Title: current.Title,
			State: current.State, Sensitive: current.Sensitive,
			Withheld: current.Withheld, Reviewing: current.Reviewing,
		}
		if current.StartedAt != nil {
			line.StartedAt = current.StartedAt.UTC().Format(time.RFC3339)
		}
		tasks = append(tasks, line)
	}
	return tasks
}

// boardMemberStatus is one board row as a MemberStatus. The board
// lists confirmed, non-revoked members only, so a board row is a
// confirmed teammate.
func boardMemberStatus(member teamboard.Member) MemberStatus {
	return MemberStatus{
		Name: member.Name, Role: string(member.Role),
		Confirmed: true, Presence: member.Presence,
		CurrentTasks: boardTaskStatuses(member),
		OmittedTasks: member.OmittedTasks,
	}
}

// boardErrorNote surfaces a maestro-side board build failure in
// the team_status note instead of silently dropping the board
// rows: the roster/task record still shows, and the note says
// the presence/current-task rows are missing and why.
func boardErrorNote(err error) string {
	return fmt.Sprintf(" Team board rows unavailable: %v — presence and "+
		"current tasks are missing from this status, not empty.", err)
}
