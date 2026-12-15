package main

import (
	"fmt"
	"time"

	"wakilmesh/internal/maestro"
	"wakilmesh/internal/protocol"
)

// Release update broadcast CLI (ADR-0017, owner order
// 2026-12-15): after deploying its own new binary, the maestro
// sends the update task to every present member itself and
// follows their announcements; the owner is brought in only by
// the release_update_overdue alert when a member does not
// respond by the deadline.

func (c *cliEnv) cmdUpdateBroadcast(args []string) error {
	fs := c.flags("update-broadcast")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	version := fs.String("version", protocol.CurrentSkillVersion,
		"release skill version (must equal this maestro's; deploy the maestro first)")
	source := fs.String("source", "",
		"official release source: https URL or repo:<owner>/<repo>@<rev>:<path> (required, no credentials)")
	fingerprint := fs.String("update-fingerprint", "",
		"update-key fingerprint from `maestro update-public` (required, public material)")
	relayURL := fs.String("relay-url", "",
		"team relay https address repeated in the brief (default: --mailbox-url)")
	respondWithin := fs.Duration("respond-within", maestro.DefaultReleaseUpdateRespondWithin,
		"deadline for a present member to accept before the owner is alerted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	relay := *relayURL
	if relay == "" {
		relay = *mailboxURL
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	outcomes, err := svc.BroadcastReleaseUpdate(c.ctx, maestro.ReleaseUpdateParams{
		Version: *version, Source: *source,
		UpdateFingerprint: *fingerprint, RelayURL: relay,
		RespondWithin: *respondWithin,
	})
	for _, outcome := range outcomes {
		deadline := "-"
		if outcome.Deadline != nil {
			deadline = outcome.Deadline.Format(time.RFC3339)
		}
		fmt.Fprintf(c.stdout, "%s announced=%s presence=%s action=%s task=%s deadline=%s\n",
			outcome.Member, outcome.Announced, outcome.Presence,
			outcome.Action, outcome.TaskID, deadline)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(c.stderr, "follow announcements with `maestro update-status`; a member who does not accept by the deadline raises release_update_overdue for the owner")
	return nil
}

func (c *cliEnv) cmdUpdateStatus(args []string) error {
	fs := c.flags("update-status")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	version := fs.String("version", protocol.CurrentSkillVersion,
		"release skill version to follow")
	if err := fs.Parse(args); err != nil {
		return err
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	rows, err := svc.ReleaseUpdateStatus(*version)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(c.stdout, "no members")
		return nil
	}
	for _, row := range rows {
		state := row.TaskState
		if state == "" {
			state = "not_sent"
		}
		deadline := "-"
		if row.Deadline != nil {
			deadline = row.Deadline.Format(time.RFC3339)
		}
		fmt.Fprintf(c.stdout, "%s announced=%s presence=%s task=%s state=%s deadline=%s done=%t overdue=%t\n",
			row.Member, row.Announced, row.Presence, row.TaskID,
			state, deadline, row.Done, row.Overdue)
	}
	return nil
}
