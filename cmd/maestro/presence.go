package main

import (
	"fmt"
	"strings"
	"time"

	"muse-maestro-bridge/internal/maestro"
)

// Presence and side-chat CLI (owner addition 2026-12-13).
// `presence` is the roster with freshness: confirmed?, role, last
// announce/heartbeat with ages, present/stale/absent under the
// documented thresholds, and in-flight tasks. `chat-open` asks a
// member to open a new side chat in their own account on a topic.

func formatAge(age *time.Duration) string {
	if age == nil {
		return "never"
	}
	return age.Round(time.Second).String() + " ago"
}

func formatStamp(at *time.Time, age *time.Duration) string {
	if at == nil {
		return "never"
	}
	return fmt.Sprintf("%s (%s)", at.Format(time.RFC3339), formatAge(age))
}

func (c *cliEnv) cmdPresence(args []string) error {
	fs := c.flags("presence")
	dbPath := c.dbFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := c.openStore(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	presentWithin, staleWithin := maestro.DefaultPresenceThresholds()
	rows, err := maestro.PresenceReport(st, maestro.Config{}, time.Now().UTC())
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout,
		"presence thresholds: present = seen within %s (available-queue dispatch window); stale = seen within %s; absent = older, never seen, or revoked\n",
		presentWithin, staleWithin)
	for _, row := range rows {
		m := row.Member
		confirmed := "pending-confirmation"
		if m.Confirmed {
			confirmed = "confirmed"
		}
		if m.Revoked {
			confirmed = "revoked"
		}
		var running []string
		for _, t := range row.RunningTasks {
			running = append(running, fmt.Sprintf("%s(%s)", t.ID, t.State))
		}
		runningText := "none"
		if len(running) > 0 {
			runningText = strings.Join(running, ",")
		}
		fmt.Fprintf(c.stdout,
			"%s presence=%s role=%s %s skill=%s last_announce=%s last_heartbeat=%s last_seen=%s running_tasks=%s\n",
			m.Name, row.State, m.CurrentRole, confirmed, m.SkillVersion,
			formatStamp(m.LastAnnounceAt, row.AnnounceAge),
			formatStamp(m.LastHeartbeatAt, row.HeartbeatAge),
			formatStamp(m.LastSeenAt, row.SeenAge),
			runningText)
	}
	return nil
}

func (c *cliEnv) cmdChatOpen(args []string) error {
	fs := c.flags("chat-open")
	dbPath := c.dbFlag(fs)
	identityPath := c.identityFlag(fs)
	mailboxURL := c.mailboxFlag(fs)
	member := fs.String("member", "", "member who should open the side chat")
	topic := fs.String("topic", "", "side-chat topic (the chat title)")
	purpose := fs.String("purpose", "", "why the chat is needed")
	taskID := fs.String("task", "", "optional task id this chat belongs to")
	idempotencyKey := fs.String("idempotency-key", "", "retry-safe idempotency key (same key+content = duplicate, no second copy)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *member == "" || *topic == "" || *purpose == "" {
		return fmt.Errorf("--member, --topic and --purpose are required")
	}
	svc, st, err := c.service(*dbPath, *identityPath, *mailboxURL, maestro.Config{})
	if err != nil {
		return err
	}
	defer st.Close()
	env, duplicate, err := svc.ChatOpen(c.ctx, *member, *topic, *purpose, *taskID, *idempotencyKey)
	if err != nil {
		return err
	}
	if duplicate {
		fmt.Fprintf(c.stdout, "duplicate %s chat.open to %s topic=%q (already queued, no second copy)\n",
			env.ID, env.To, *topic)
		return nil
	}
	// Presence is advisory here: the request queues durably either
	// way, but the operator should know if nobody is around to act.
	if rows, err := svc.Presence(); err == nil {
		for _, row := range rows {
			if row.Member.Name == *member && row.State != maestro.PresencePresent {
				fmt.Fprintf(c.stderr,
					"note: %s is %s (last seen %s); chat.open queues durably and delivers on return\n",
					*member, row.State, formatAge(row.SeenAge))
			}
		}
	}
	fmt.Fprintf(c.stdout, "queued %s chat.open to %s topic=%q\n", env.ID, env.To, *topic)
	return nil
}
