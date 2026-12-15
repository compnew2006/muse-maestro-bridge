package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"wakilmesh/internal/protocol"
)

// ErrJoinRejected marks a join refused for a claim/roster reason
// (as opposed to a storage failure): the caller acks the transport
// message away instead of retrying it forever.
var ErrJoinRejected = errors.New("store: join rejected")

// JoinMember redeems an invite and registers the joining member in
// one transaction. The invite claim must match the announced member
// and role before anything is consumed, so presenting someone
// else's invite (or joining with different keys under a taken name)
// does not burn it. The member registers pending owner fingerprint
// confirmation (ADR-0006). Rejection reasons are audited by class;
// the invite secret never reaches the log.
func (s *Store) JoinMember(join protocol.JoinPayload, now time.Time) (Member, error) {
	if err := requireNow(now); err != nil {
		return Member{}, err
	}
	if len(join.SkillVersion) > 128 {
		return Member{}, fmt.Errorf("%w: skill version too long", ErrJoinRejected)
	}
	if err := join.Identity.Validate(); err != nil {
		return Member{}, err
	}
	fingerprint, err := join.Identity.Fingerprint()
	if err != nil {
		return Member{}, err
	}
	if join.Fingerprint != fingerprint {
		return Member{}, fmt.Errorf("%w: fingerprint does not match announced keys", ErrJoinRejected)
	}
	capsJSON, err := json.Marshal(join.Capabilities)
	if err != nil {
		return Member{}, err
	}
	if join.Capabilities == nil {
		capsJSON = []byte("[]")
	}
	var member Member
	err = s.withTxAudited(func(tx *sql.Tx) error {
		reject := func(reason string, sentinel error) error {
			if _, err := appendAuditTx(tx, "maestro", "member.join_rejected",
				join.Identity.Member, map[string]any{"reason": reason}, now); err != nil {
				return err
			}
			return &rejection{sentinel}
		}
		// Join rate limit (Task 13, ADR-0006 §4): a burst of
		// rejected joins pauses further joins for the window
		// without burning a valid invite. Rate-limited refusals
		// themselves do not extend the window.
		limits, err := limitsTx(tx)
		if err != nil {
			return err
		}
		failures, err := countTx(tx,
			`SELECT COUNT(*) FROM audit
			 WHERE kind IN ('member.join_rejected', 'invite.rejected')
			   AND at > ? AND detail NOT LIKE '%rate_limited%'`,
			nanos(now.Add(-time.Hour)))
		if err != nil {
			return err
		}
		if failures >= limits.MaxJoinFailuresPerHour {
			return reject("rate_limited", fmt.Errorf("%w: join rate limit %d/hour",
				ErrQuotaExceeded, limits.MaxJoinFailuresPerHour))
		}
		hash := protocol.HashInviteSecret(join.InviteSecret)
		var claimMember string
		var claimRole protocol.Role
		var expiresAt int64
		var consumedAt sql.NullInt64
		var revoked, instant int
		var expectedFingerprint string
		err = tx.QueryRow(
			`SELECT member, role, expires_at, consumed_at, revoked, instant, expected_fingerprint
			 FROM invites WHERE hash = ?`, hash).
			Scan(&claimMember, &claimRole, &expiresAt, &consumedAt, &revoked, &instant, &expectedFingerprint)
		if errors.Is(err, sql.ErrNoRows) {
			return reject("invite_invalid", protocol.ErrInviteInvalid)
		}
		if err != nil {
			return err
		}
		switch {
		case revoked != 0:
			return reject("invite_revoked", protocol.ErrInviteRevoked)
		case consumedAt.Valid:
			return reject("invite_used", protocol.ErrInviteUsed)
		case !now.UTC().Before(fromNanos(expiresAt)):
			return reject("invite_expired", protocol.ErrInviteExpired)
		}
		claim := protocol.InviteClaim{
			Member: claimMember, Role: claimRole, ExpiresAt: fromNanos(expiresAt),
		}
		announce := protocol.AnnouncePayload{
			Identity: join.Identity, Fingerprint: join.Fingerprint,
			SkillVersion: join.SkillVersion, Capabilities: join.Capabilities,
		}
		if claimRole == protocol.RoleMaestro {
			return reject("maestro_invite", fmt.Errorf("%w: invites cannot grant the maestro role", ErrJoinRejected))
		}
		if err := protocol.ValidateJoinClaim(claim, announce); err != nil {
			return reject("claim_mismatch", fmt.Errorf("%w: %v", ErrJoinRejected, err))
		}
		// Instant join (ADR-0015): auto-confirm in this same
		// transaction only when the invite is instant, the role is
		// worker/reviewer (maestro rejected above), and a recorded
		// expected fingerprint — from the member's own reply in the
		// owner's chat, recorded before joining — matches the
		// announced fingerprint. A recorded mismatch does not accept the
		// join visibly without consuming the invite. No recorded
		// expectation means joined-pending, never auto-confirmed.
		autoConfirm := false
		if instant != 0 && expectedFingerprint != "" {
			if NormalizeFingerprint(expectedFingerprint) != NormalizeFingerprint(fingerprint) {
				return reject("fingerprint_mismatch",
					fmt.Errorf("%w: announced fingerprint does not match the recorded expected fingerprint", ErrJoinRejected))
			}
			autoConfirm = true
		}
		// A reserved renamed-away name cannot be joined until the
		// owner releases it (ADR-0011), even with an invite issued
		// before the rename (the rename revokes those, this is
		// defense in depth). The invite is not consumed.
		if err := guardReservedNameTx(tx, join.Identity.Member); err != nil {
			return reject("name_reserved", fmt.Errorf("%w: %v", ErrJoinRejected, err))
		}
		existing, ok, err := getMemberTx(tx, join.Identity.Member)
		if err != nil {
			return err
		}
		if ok && existing.Revoked {
			return reject("revoked", fmt.Errorf("%w: %s", protocol.ErrRevokedMember, join.Identity.Member))
		}
		if ok && (!bytes.Equal(existing.SigningPublicKey, join.Identity.SigningPublicKey) ||
			!bytes.Equal(existing.EncryptionPublicKey, join.Identity.EncryptionPublicKey)) {
			return reject("different_keys",
				fmt.Errorf("%w: member %q already registered with different keys",
					ErrJoinRejected, join.Identity.Member))
		}
		if !ok {
			if err := checkMemberQuotaTx(tx, "maestro", join.Identity.Member, now); err != nil {
				return err
			}
		}
		// All checks passed: consume the invite exactly once.
		res, err := tx.Exec(
			`UPDATE invites SET consumed_at = ?
			 WHERE hash = ? AND consumed_at IS NULL AND revoked = 0`,
			nanos(now), hash)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return reject("invite_used", protocol.ErrInviteUsed)
		}
		if ok {
			// A join is a sealed member.announce: it stamps the
			// announce presence signal, not the heartbeat one.
			if _, err := tx.Exec(
				`UPDATE members SET skill_version = ?, capabilities = ?,
					confirmed = CASE WHEN ? THEN 1 ELSE confirmed END,
					last_seen_at = ?, last_announce_at = ?, updated_at = ? WHERE name = ?`,
				join.SkillVersion, string(capsJSON), boolInt(autoConfirm), nanos(now), nanos(now), nanos(now),
				join.Identity.Member); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(
				`INSERT INTO members (`+memberColumns+`)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, NULL)`,
				join.Identity.Member, join.Identity.Role, join.Identity.Role, join.Identity.Role,
				join.Identity.SigningPublicKey, join.Identity.EncryptionPublicKey,
				fingerprint, boolInt(autoConfirm), join.SkillVersion, string(capsJSON),
				nanos(now), nanos(now), nanos(now), nanos(now)); err != nil {
				return err
			}
		}
		if _, err := appendAuditTx(tx, "maestro", "member.joined", join.Identity.Member,
			map[string]any{"role": string(join.Identity.Role),
				"fingerprint": fingerprint, "skill_version": join.SkillVersion,
				"rejoin": ok, "instant": instant != 0,
				"auto_confirmed": autoConfirm}, now); err != nil {
			return err
		}
		if autoConfirm {
			if _, err := appendAuditTx(tx, "maestro", "fingerprint.auto_confirmed", join.Identity.Member,
				map[string]any{"fingerprint": fingerprint,
					"basis": "instant invite, recorded expected fingerprint matched announcement"}, now); err != nil {
				return err
			}
		}
		member, _, err = getMemberTx(tx, join.Identity.Member)
		return err
	})
	return member, err
}
