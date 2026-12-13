package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Task 13 operating limits: hard quotas enforced in the maestro
// store transactions themselves, not by convention. Defaults are
// sized for the five-account launch (maestro + 2 workers +
// 2 reviewers) with headroom; the owner sets real values with
// `maestro limits`. Limits persist in meta so CLI beside serve
// enforces the same numbers. Zero is never "unlimited" here —
// validation requires positive caps, so a typo cannot silently
// remove a guard.
var (
	ErrQuotaExceeded = errors.New("store: operating limit exceeded")
	ErrStaleSkill    = errors.New("store: stale skill version blocked from sensitive work")
)

type OperatingLimits struct {
	MaxMembers             int `json:"max_members"`                // non-maestro, unrevoked
	MaxActiveTasks         int `json:"max_active_tasks"`           // not accepted/cancelled
	MaxActiveProjects      int `json:"max_active_projects"`        // state=active
	MaxQueuedPerMember     int `json:"max_queued_per_member"`      // unacked queue rows
	MaxInvitesPerHour      int `json:"max_invites_per_hour"`       // invite.issued audit
	MaxJoinFailuresPerHour int `json:"max_join_failures_per_hour"` // rejected joins, then rate-limit
}

func DefaultOperatingLimits() OperatingLimits {
	return OperatingLimits{
		MaxMembers: 16, MaxActiveTasks: 100, MaxActiveProjects: 20,
		MaxQueuedPerMember: 1000, MaxInvitesPerHour: 20, MaxJoinFailuresPerHour: 30,
	}
}

func (l OperatingLimits) validate() error {
	for name, v := range map[string]int{
		"max_members": l.MaxMembers, "max_active_tasks": l.MaxActiveTasks,
		"max_active_projects": l.MaxActiveProjects, "max_queued_per_member": l.MaxQueuedPerMember,
		"max_invites_per_hour": l.MaxInvitesPerHour, "max_join_failures_per_hour": l.MaxJoinFailuresPerHour,
	} {
		if v < 1 || v > 100000 {
			return fmt.Errorf("store: operating limit %s=%d outside 1..100000", name, v)
		}
	}
	return nil
}

const limitsMetaKey = "operating_limits_v1"

func limitsTx(tx *sql.Tx) (OperatingLimits, error) {
	var raw string
	err := tx.QueryRow(`SELECT value FROM meta WHERE key = ?`, limitsMetaKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultOperatingLimits(), nil
	}
	if err != nil {
		return OperatingLimits{}, err
	}
	var limits OperatingLimits
	if err := json.Unmarshal([]byte(raw), &limits); err != nil {
		return OperatingLimits{}, fmt.Errorf("store: stored operating limits corrupt: %w", err)
	}
	if err := limits.validate(); err != nil {
		return OperatingLimits{}, err
	}
	return limits, nil
}

// OperatingLimits returns the persisted limits (defaults if unset).
func (s *Store) OperatingLimits() (OperatingLimits, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var limits OperatingLimits
	err := s.withTxLocked(func(tx *sql.Tx) error {
		var err error
		limits, err = limitsTx(tx)
		return err
	})
	return limits, err
}

// SetOperatingLimits persists owner-set limits and audits the change.
func (s *Store) SetOperatingLimits(limits OperatingLimits, actor string, now time.Time) error {
	if err := limits.validate(); err != nil {
		return err
	}
	if actor == "" {
		return errors.New("store: limits actor is required")
	}
	if err := requireNow(now); err != nil {
		return err
	}
	raw, err := json.Marshal(limits)
	if err != nil {
		return err
	}
	return s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, limitsMetaKey, string(raw)); err != nil {
			return err
		}
		_, err := appendAuditTx(tx, actor, "limits.updated", "operating_limits", map[string]any{
			"max_members": limits.MaxMembers, "max_active_tasks": limits.MaxActiveTasks,
			"max_active_projects": limits.MaxActiveProjects, "max_queued_per_member": limits.MaxQueuedPerMember,
			"max_invites_per_hour":       limits.MaxInvitesPerHour,
			"max_join_failures_per_hour": limits.MaxJoinFailuresPerHour,
		}, now)
		return err
	})
}

func countTx(tx *sql.Tx, query string, args ...any) (int, error) {
	var n int
	err := tx.QueryRow(query, args...).Scan(&n)
	return n, err
}

// quotaReject audits and returns a rejection wrapping ErrQuotaExceeded.
func quotaReject(tx *sql.Tx, actor, subject, limit string, cap int, now time.Time) error {
	if _, err := appendAuditTx(tx, actor, "quota.exceeded", subject,
		map[string]any{"limit": limit, "cap": cap}, now); err != nil {
		return err
	}
	return &rejection{fmt.Errorf("%w: %s cap %d", ErrQuotaExceeded, limit, cap)}
}

func checkMemberQuotaTx(tx *sql.Tx, actor, subject string, now time.Time) error {
	limits, err := limitsTx(tx)
	if err != nil {
		return err
	}
	n, err := countTx(tx, `SELECT COUNT(*) FROM members WHERE revoked = 0 AND current_role != 'maestro'`)
	if err != nil {
		return err
	}
	if n >= limits.MaxMembers {
		return quotaReject(tx, actor, subject, "max_members", limits.MaxMembers, now)
	}
	return nil
}

func checkActiveTaskQuotaTx(tx *sql.Tx, actor, subject string, now time.Time) error {
	limits, err := limitsTx(tx)
	if err != nil {
		return err
	}
	n, err := countTx(tx, `SELECT COUNT(*) FROM tasks WHERE state NOT IN (?, ?, ?, ?)`,
		string(TaskAccepted), string(TaskCancelled), string(TaskRejected), string(TaskOutcomeResolved))
	if err != nil {
		return err
	}
	if n >= limits.MaxActiveTasks {
		return quotaReject(tx, actor, subject, "max_active_tasks", limits.MaxActiveTasks, now)
	}
	return nil
}

func checkActiveProjectQuotaTx(tx *sql.Tx, actor, subject string, now time.Time) error {
	limits, err := limitsTx(tx)
	if err != nil {
		return err
	}
	n, err := countTx(tx, `SELECT COUNT(*) FROM projects WHERE state = ?`, string(ProjectActive))
	if err != nil {
		return err
	}
	if n >= limits.MaxActiveProjects {
		return quotaReject(tx, actor, subject, "max_active_projects", limits.MaxActiveProjects, now)
	}
	return nil
}
