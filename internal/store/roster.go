package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
)

// Member is one roster row: identity keys and fingerprint, the role
// the identity was registered with, the owner's default assignment,
// the current assignment (maestro may reassign; changes are logged),
// skill version and capabilities from the last announce, and last
// seen. Confirmed means the owner confirmed the fingerprint through
// a channel other than the join announcement (ADR-0006); sensitive
// work waits for it.
type Member struct {
	Name                string
	IdentityRole        protocol.Role
	DefaultRole         protocol.Role
	CurrentRole         protocol.Role
	SigningPublicKey    []byte
	EncryptionPublicKey []byte
	Fingerprint         string
	Confirmed           bool
	Revoked             bool
	SkillVersion        string
	Capabilities        []string
	JoinedAt            time.Time
	UpdatedAt           time.Time
	LastSeenAt          *time.Time
	// LastAnnounceAt / LastHeartbeatAt are the separate presence
	// stamps (schema v8): when the member last announced
	// (member.announce, join included) and last heartbeated.
	// LastSeenAt is the newest of announce, heartbeat, and any
	// other authenticated envelope from the member. Nil means the
	// signal was never recorded (or predates schema v8).
	LastAnnounceAt  *time.Time
	LastHeartbeatAt *time.Time
}

// PublicIdentity returns the member's public identity carrying the
// current role (what signature/override checks must see).
func (m Member) PublicIdentity() protocol.PublicIdentity {
	return protocol.PublicIdentity{
		Member:              m.Name,
		Role:                m.CurrentRole,
		SigningPublicKey:    append([]byte(nil), m.SigningPublicKey...),
		EncryptionPublicKey: append([]byte(nil), m.EncryptionPublicKey...),
	}
}

func scanMember(row interface{ Scan(...any) error }) (Member, error) {
	var m Member
	var confirmed, revoked int
	var capabilities string
	var joined, updated int64
	var lastSeen, lastAnnounce, lastHeartbeat sql.NullInt64
	err := row.Scan(&m.Name, &m.IdentityRole, &m.DefaultRole, &m.CurrentRole,
		&m.SigningPublicKey, &m.EncryptionPublicKey, &m.Fingerprint,
		&confirmed, &revoked, &m.SkillVersion, &capabilities,
		&joined, &updated, &lastSeen, &lastAnnounce, &lastHeartbeat)
	if err != nil {
		return Member{}, err
	}
	m.Confirmed = confirmed != 0
	m.Revoked = revoked != 0
	if err := json.Unmarshal([]byte(capabilities), &m.Capabilities); err != nil {
		return Member{}, fmt.Errorf("store: member %s capabilities: %w", m.Name, err)
	}
	m.JoinedAt = fromNanos(joined)
	m.UpdatedAt = fromNanos(updated)
	m.LastSeenAt = nullNanos(lastSeen)
	m.LastAnnounceAt = nullNanos(lastAnnounce)
	m.LastHeartbeatAt = nullNanos(lastHeartbeat)
	return m, nil
}

const memberColumns = `name, identity_role, default_role, current_role,
	signing_public_key, encryption_public_key, fingerprint,
	confirmed, revoked, skill_version, capabilities,
	joined_at, updated_at, last_seen_at, last_announce_at, last_heartbeat_at`

func getMemberTx(tx *sql.Tx, name string) (Member, bool, error) {
	member, err := scanMember(tx.QueryRow(
		`SELECT `+memberColumns+` FROM members WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Member{}, false, nil
	}
	if err != nil {
		return Member{}, false, err
	}
	return member, true, nil
}

// GetMember returns one roster member.
func (s *Store) GetMember(name string) (Member, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	member, err := scanMember(s.db.QueryRow(
		`SELECT `+memberColumns+` FROM members WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return Member{}, false, nil
	}
	if err != nil {
		return Member{}, false, err
	}
	return member, true, nil
}

// ListMembers returns the whole roster, revoked included, by name.
func (s *Store) ListMembers() ([]Member, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT ` + memberColumns + ` FROM members ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var members []Member
	for rows.Next() {
		member, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

// RegisterMember adds a public identity to the roster pending owner
// fingerprint confirmation. Re-registering the same keys is
// idempotent (skill/capabilities refresh); different keys under an
// existing name are not accepted — key change is rotation or a new join,
// never a silent replacement. A revoked identity stays not accepted.
func (s *Store) RegisterMember(pub protocol.PublicIdentity, skillVersion string, capabilities []string, actor string, now time.Time) (Member, error) {
	if len(skillVersion) > 128 {
		return Member{}, errors.New("store: skill version too long")
	}
	if err := pub.Validate(); err != nil {
		return Member{}, err
	}
	if err := requireNow(now); err != nil {
		return Member{}, err
	}
	fingerprint, err := pub.Fingerprint()
	if err != nil {
		return Member{}, err
	}
	capsJSON, err := json.Marshal(capabilities)
	if err != nil {
		return Member{}, err
	}
	if capabilities == nil {
		capsJSON = []byte("[]")
	}
	var member Member
	err = s.withTxAudited(func(tx *sql.Tx) error {
		// A reserved renamed-away name cannot be registered
		// until released (ADR-0011).
		if err := guardReservedNameTx(tx, pub.Member); err != nil {
			if _, auditErr := appendAuditTx(tx, actor, "member.register_rejected", pub.Member,
				map[string]any{"reason": "name_reserved"}, now); auditErr != nil {
				return auditErr
			}
			return &rejection{err}
		}
		existing, ok, err := getMemberTx(tx, pub.Member)
		if err != nil {
			return err
		}
		if ok {
			if existing.Revoked {
				if _, err := appendAuditTx(tx, actor, "member.register_rejected", pub.Member,
					map[string]any{"reason": "revoked"}, now); err != nil {
					return err
				}
				return &rejection{fmt.Errorf("%w: %s", protocol.ErrRevokedMember, pub.Member)}
			}
			if !bytes.Equal(existing.SigningPublicKey, pub.SigningPublicKey) ||
				!bytes.Equal(existing.EncryptionPublicKey, pub.EncryptionPublicKey) {
				if _, err := appendAuditTx(tx, actor, "member.register_rejected", pub.Member,
					map[string]any{"reason": "different_keys"}, now); err != nil {
					return err
				}
				return &rejection{fmt.Errorf("store: member %q already registered with different keys", pub.Member)}
			}
			if skillVersion != "" || capabilities != nil {
				if _, err := tx.Exec(
					`UPDATE members SET skill_version = ?, capabilities = ?, updated_at = ?
					 WHERE name = ?`,
					skillVersion, string(capsJSON), nanos(now), pub.Member); err != nil {
					return err
				}
			}
			member, _, err = getMemberTx(tx, pub.Member)
			return err
		}
		if pub.Role != protocol.RoleMaestro {
			if err := checkMemberQuotaTx(tx, actor, pub.Member, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO members (`+memberColumns+`)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, ?, ?, NULL, NULL)`,
			pub.Member, pub.Role, pub.Role, pub.Role,
			pub.SigningPublicKey, pub.EncryptionPublicKey, fingerprint,
			skillVersion, string(capsJSON), nanos(now), nanos(now), nanos(now)); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, actor, "member.registered", pub.Member,
			map[string]any{"role": string(pub.Role), "fingerprint": fingerprint,
				"skill_version": skillVersion}, now); err != nil {
			return err
		}
		member, _, err = getMemberTx(tx, pub.Member)
		return err
	})
	return member, err
}

// NormalizeFingerprint canonicalizes a fingerprint for comparison:
// upper-case, separators removed. Empty stays empty.
func NormalizeFingerprint(fp string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(fp)))
}

// ConfirmFingerprint records the owner's fingerprint confirmation.
// The caller must supply the fingerprint the owner read from the
// member's own chat or recorded in advance — never the value from
// the join announcement itself (ADR-0006). A mismatch is audited
// and refused; the member stays pending.
func (s *Store) ConfirmFingerprint(member, fingerprint, actor string, now time.Time) error {
	return s.withTxAudited(func(tx *sql.Tx) error {
		existing, ok, err := getMemberTx(tx, member)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", protocol.ErrUnknownMember, member)
		}
		if existing.Revoked {
			return fmt.Errorf("%w: %s", protocol.ErrRevokedMember, member)
		}
		if NormalizeFingerprint(fingerprint) != NormalizeFingerprint(existing.Fingerprint) {
			if _, err := appendAuditTx(tx, actor, "fingerprint.rejected", member, nil, now); err != nil {
				return err
			}
			return &rejection{errors.New("store: fingerprint does not match registered identity")}
		}
		if _, err := tx.Exec(
			`UPDATE members SET confirmed = 1, updated_at = ? WHERE name = ?`,
			nanos(now), member); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "fingerprint.confirmed", member,
			map[string]any{"fingerprint": existing.Fingerprint}, now)
		return err
	})
}

// changeRoleTx reassigns a member's current or default role
// inside a transaction. Role changes are a sensitive action
// (ADR-0006): the only path here is ExecuteRoleChange spending a
// recorded owner approval. The fingerprint and confirmation are
// untouched — identity is not role.
func changeRoleTx(tx *sql.Tx, member string, role protocol.Role, isDefault bool, actor, reason string, now time.Time) (Member, error) {
	existing, ok, err := getMemberTx(tx, member)
	if err != nil {
		return Member{}, err
	}
	if !ok {
		return Member{}, fmt.Errorf("%w: %s", protocol.ErrUnknownMember, member)
	}
	if existing.Revoked {
		return Member{}, fmt.Errorf("%w: %s", protocol.ErrRevokedMember, member)
	}
	from := existing.CurrentRole
	column, kind := "current_role", "role.changed"
	if isDefault {
		from, column, kind = existing.DefaultRole, "default_role", "role.default_changed"
	}
	if from != role {
		if _, err := tx.Exec(
			`UPDATE members SET `+column+` = ?, updated_at = ? WHERE name = ?`,
			role, nanos(now), member); err != nil {
			return Member{}, err
		}
		if _, err := appendAuditTx(tx, actor, kind, member,
			map[string]any{"from": string(from), "to": string(role), "reason": reason}, now); err != nil {
			return Member{}, err
		}
	}
	updated, _, err := getMemberTx(tx, member)
	return updated, err
}

// RevokeMember revokes a member's identity and any live invite:
// later envelopes from it are rejected and audited, no work is
// assigned, other members are unaffected (ADR-0006).
func (s *Store) RevokeMember(member, actor, reason string, now time.Time) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("store: revocation requires a reason")
	}
	if len(reason) > 512 {
		return errors.New("store: revocation reason too long")
	}
	return s.withTx(func(tx *sql.Tx) error {
		existing, ok, err := getMemberTx(tx, member)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", protocol.ErrUnknownMember, member)
		}
		if existing.Revoked {
			return nil
		}
		if _, err := tx.Exec(
			`UPDATE members SET revoked = 1, confirmed = 0, updated_at = ? WHERE name = ?`,
			nanos(now), member); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE invites SET revoked = 1
			 WHERE member = ? AND consumed_at IS NULL AND revoked = 0`, member); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "member.revoked", member,
			map[string]any{"reason": reason, "fingerprint": existing.Fingerprint}, now)
		return err
	})
}

// TouchMember records last-seen (any authenticated activity) and
// refreshes skill version/capabilities when supplied. It stamps
// neither presence signal: TouchAnnounce/TouchHeartbeat own those.
// A skill-version change is audited; plain touches are covered by
// the message audit entry.
func (s *Store) TouchMember(member, skillVersion string, capabilities []string, now time.Time) error {
	return s.touchMember(member, skillVersion, capabilities, "", now)
}

// TouchAnnounce is TouchMember plus the last-announce presence
// stamp (member.announce received).
func (s *Store) TouchAnnounce(member, skillVersion string, capabilities []string, now time.Time) error {
	return s.touchMember(member, skillVersion, capabilities, "last_announce_at", now)
}

// TouchHeartbeat is TouchMember plus the last-heartbeat presence
// stamp (heartbeat received).
func (s *Store) TouchHeartbeat(member, skillVersion string, now time.Time) error {
	return s.touchMember(member, skillVersion, nil, "last_heartbeat_at", now)
}

func (s *Store) touchMember(member, skillVersion string, capabilities []string, stampColumn string, now time.Time) error {
	if len(skillVersion) > 128 {
		return errors.New("store: skill version too long")
	}
	return s.withTx(func(tx *sql.Tx) error {
		existing, ok, err := getMemberTx(tx, member)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", protocol.ErrUnknownMember, member)
		}
		if skillVersion != "" && skillVersion != existing.SkillVersion {
			if _, err := appendAuditTx(tx, "maestro", "member.skill_changed", member,
				map[string]any{"from": existing.SkillVersion, "to": skillVersion}, now); err != nil {
				return err
			}
		}
		if skillVersion == "" {
			skillVersion = existing.SkillVersion
		}
		caps := existing.Capabilities
		if capabilities != nil {
			caps = capabilities
		}
		capsJSON, err := json.Marshal(caps)
		if err != nil {
			return err
		}
		if caps == nil {
			capsJSON = []byte("[]")
		}
		stamp := ""
		if stampColumn != "" {
			// Column name is one of two literals chosen above,
			// never caller input.
			stamp = ", " + stampColumn + " = " + fmt.Sprint(nanos(now))
		}
		_, err = tx.Exec(
			`UPDATE members SET last_seen_at = ?, skill_version = ?, capabilities = ?, updated_at = ?`+stamp+`
			 WHERE name = ?`,
			nanos(now), skillVersion, string(capsJSON), nanos(now), member)
		return err
	})
}

// ApplyRotation installs fresh keys from an old-key-signed rotation
// statement. The statement must preserve the identity role (a role
// change is a roster decision, never a self-signed rotation), and
// owner confirmation resets until the new fingerprint is confirmed.
func (s *Store) ApplyRotation(stmt protocol.RotationStatement, actor string, now time.Time) error {
	return s.withTxAudited(func(tx *sql.Tx) error {
		existing, ok, err := getMemberTx(tx, stmt.Member)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: %s", protocol.ErrUnknownMember, stmt.Member)
		}
		if existing.Revoked {
			return fmt.Errorf("%w: %s", protocol.ErrRevokedMember, stmt.Member)
		}
		trusted := existing.PublicIdentity()
		trusted.Role = existing.IdentityRole
		if err := protocol.VerifyRotation(trusted, stmt); err != nil {
			if _, auditErr := appendAuditTx(tx, actor, "member.rotation_rejected", stmt.Member,
				map[string]any{"reason": err.Error()}, now); auditErr != nil {
				return auditErr
			}
			return &rejection{err}
		}
		if _, err := tx.Exec(
			`UPDATE members SET signing_public_key = ?, encryption_public_key = ?,
				fingerprint = ?, confirmed = 0, updated_at = ?
			 WHERE name = ?`,
			stmt.Identity.SigningPublicKey, stmt.Identity.EncryptionPublicKey,
			stmt.Fingerprint, nanos(now), stmt.Member); err != nil {
			return err
		}
		_, err = appendAuditTx(tx, actor, "member.rotated", stmt.Member,
			map[string]any{"old_fingerprint": existing.Fingerprint,
				"new_fingerprint": stmt.Fingerprint}, now)
		return err
	})
}
