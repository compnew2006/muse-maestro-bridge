package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"wakilmesh/internal/protocol"
	"wakilmesh/internal/task"
)

// Member rename (ADR-0011, owner order 2026-12-14): a member keeps
// its keys, roles, confirmation, tasks, review seats, queue, and
// history under a new name. The fingerprint changes — it covers
// the name — so the rename audit entry links the old and new
// fingerprints, and the recorded owner approval that authorized
// the rename is what carries the owner's confirmation across:
// confirmed stays as it was, never silently reset and never
// silently granted.
//
// The old name stays reserved (member_aliases, state=reserved):
// in-flight envelopes signed/sealed under it still verify against
// the same keys and route to the new name, while invite, join,
// registration, and rename onto it are not accepted. Releasing the old
// name for a fresh join is a separate explicit owner-approved act
// (RequestMemberNameRelease), because after a release plus a new
// join, late mail under the old name belongs to the new holder —
// the operator drains the queue first.
//
// What moves in the rename transaction is every live reference:
// roster, dedup, queue routing columns, alerts, task assignee and
// candidate/excluded/past lists, task results, review executor
// and seats, artifact/project authorship and step assignees,
// evidence deletion orders, and evidence lifecycle holds.
// Append-only history (audit, traces, false-commits, effects,
// project checkpoints, past approvals/overrides) keeps the name
// as it was at the time; the member.renamed audit entry and the
// alias row are the durable old->new link. Queued envelope wire
// bytes are never rewritten: signature and payload sealing bind
// the original names, and the alias acceptance path verifies and
// opens them as addressed.
//
// The maestro itself cannot be renamed here: every client pins
// the maestro name and fingerprint at init, so renaming it would
// strand the whole roster. That is a re-install, not a rename.

// Alias states.
const (
	AliasReserved = "reserved"
	AliasReleased = "released"
)

// ErrMemberNameReserved marks a name held by a rename alias: it
// routes to the renamed member and cannot be claimed.
var ErrMemberNameReserved = errors.New("store: member name is reserved by a rename")

// MemberAlias is one renamed-away name and where it points.
type MemberAlias struct {
	OldName    string
	NewName    string
	State      string // reserved | released
	RenamedAt  time.Time
	ReleasedAt *time.Time
	ApprovalID string
	Reason     string
}

func scanAlias(row interface{ Scan(...any) error }) (MemberAlias, error) {
	var a MemberAlias
	var renamed int64
	var released sql.NullInt64
	err := row.Scan(&a.OldName, &a.NewName, &a.State, &renamed, &released,
		&a.ApprovalID, &a.Reason)
	if err != nil {
		return MemberAlias{}, err
	}
	a.RenamedAt = fromNanos(renamed)
	a.ReleasedAt = nullNanos(released)
	return a, nil
}

const aliasColumns = `old_name, new_name, state, renamed_at, released_at, approval_id, reason`

func aliasTx(tx *sql.Tx, oldName string) (MemberAlias, bool, error) {
	a, err := scanAlias(tx.QueryRow(
		`SELECT `+aliasColumns+` FROM member_aliases WHERE old_name = ?`, oldName))
	if errors.Is(err, sql.ErrNoRows) {
		return MemberAlias{}, false, nil
	}
	if err != nil {
		return MemberAlias{}, false, err
	}
	return a, true, nil
}

// reservedAliasTx returns the alias reserving name, if any.
func reservedAliasTx(tx *sql.Tx, name string) (MemberAlias, bool, error) {
	a, ok, err := aliasTx(tx, name)
	if err != nil || !ok || a.State != AliasReserved {
		return MemberAlias{}, false, err
	}
	return a, true, nil
}

// guardReservedNameTx does not accept claiming a reserved old name
// (invite issue, join, registration). The error names where the
// name now routes so the operator is never guessing.
func guardReservedNameTx(tx *sql.Tx, name string) error {
	a, reserved, err := reservedAliasTx(tx, name)
	if err != nil {
		return err
	}
	if reserved {
		return fmt.Errorf("%w: %q was renamed to %q; release it explicitly (rename-release) before reusing it",
			ErrMemberNameReserved, name, a.NewName)
	}
	return nil
}

// ResolveMemberName maps a name to the roster member it currently
// means: the name itself when it is a member, the rename target
// when it is a reserved old name (viaAlias=true), or the name
// unchanged when it means nobody (callers then decline as unknown).
func (s *Store) ResolveMemberName(name string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM members WHERE name = ?`, name).Scan(&count); err != nil {
		return "", false, err
	}
	if count > 0 {
		return name, false, nil
	}
	var target string
	err := s.db.QueryRow(
		`SELECT new_name FROM member_aliases WHERE old_name = ? AND state = ?`,
		name, AliasReserved).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return name, false, nil
	}
	if err != nil {
		return "", false, err
	}
	return target, true, nil
}

// resolveNameTx is ResolveMemberName inside a transaction.
func resolveNameTx(tx *sql.Tx, name string) (string, bool, error) {
	if _, ok, err := getMemberTx(tx, name); err != nil {
		return "", false, err
	} else if ok {
		return name, false, nil
	}
	a, reserved, err := reservedAliasTx(tx, name)
	if err != nil {
		return "", false, err
	}
	if reserved {
		return a.NewName, true, nil
	}
	return name, false, nil
}

// NamesSameMember reports whether two names mean the same roster
// member (one may be the other's reserved old name). Transport
// sender checks use it so a mailbox rename and a client rename
// need not land in the same instant.
func (s *Store) NamesSameMember(a, b string) bool {
	if a == b {
		return true
	}
	ra, _, errA := s.ResolveMemberName(a)
	rb, _, errB := s.ResolveMemberName(b)
	return errA == nil && errB == nil && ra == rb
}

// ListAliases returns every rename alias, reserved and released.
func (s *Store) ListAliases() ([]MemberAlias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT ` + aliasColumns + ` FROM member_aliases ORDER BY old_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemberAlias
	for rows.Next() {
		a, err := scanAlias(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// validateRenameTx checks a rename against current state and
// returns the member plus the fingerprint it will carry under
// the new name (same keys, name covered by the hash).
func validateRenameTx(tx *sql.Tx, from, to string) (Member, string, error) {
	if !protocol.ValidMemberName(to) {
		return Member{}, "", fmt.Errorf("store: invalid member name %q", to)
	}
	if to == from {
		return Member{}, "", fmt.Errorf("store: %q is already the member's name", to)
	}
	if to == "owner" {
		// "owner" is the audit actor for the human; a member with
		// that name would make attribution ambiguous.
		return Member{}, "", fmt.Errorf("store: member name %q is reserved for the owner", to)
	}
	member, ok, err := getMemberTx(tx, from)
	if err != nil {
		return Member{}, "", err
	}
	if !ok {
		if a, reserved, err := reservedAliasTx(tx, from); err == nil && reserved {
			return Member{}, "", fmt.Errorf("%w: %s (renamed to %s)",
				protocol.ErrUnknownMember, from, a.NewName)
		}
		return Member{}, "", fmt.Errorf("%w: %s", protocol.ErrUnknownMember, from)
	}
	if member.Revoked {
		return Member{}, "", fmt.Errorf("%w: %s (a revoked identity is not renamed)",
			protocol.ErrRevokedMember, from)
	}
	if member.IdentityRole == protocol.RoleMaestro || member.CurrentRole == protocol.RoleMaestro {
		return Member{}, "", fmt.Errorf(
			"store: the maestro %q cannot be renamed: every client pins its name and fingerprint at init; that is a re-install, not a rename", from)
	}
	if _, exists, err := getMemberTx(tx, to); err != nil {
		return Member{}, "", err
	} else if exists {
		return Member{}, "", fmt.Errorf("store: member name %q is already on the roster", to)
	}
	if err := guardReservedNameTx(tx, to); err != nil {
		return Member{}, "", err
	}
	pub := member.PublicIdentity()
	pub.Member = to
	fingerprint, err := pub.Fingerprint()
	if err != nil {
		return Member{}, "", err
	}
	return member, fingerprint, nil
}

type renameKey struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

// RequestMemberRename records a pending owner approval for a
// rename (identity act, like a role change). Nothing moves until
// the owner approves and ExecuteMemberRename spends the approval
// exactly once on the exact approved from->to.
func (s *Store) RequestMemberRename(from, to, actor, reason string, now time.Time) (ApprovalRequest, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ApprovalRequest{}, fmt.Errorf("store: rename request requires actor and reason")
	}
	var req ApprovalRequest
	err := s.withTxAudited(func(tx *sql.Tx) error {
		if _, _, err := validateRenameTx(tx, from, to); err != nil {
			return &rejection{err}
		}
		key, _ := json.Marshal(renameKey{From: from, To: to, Reason: reason})
		var err error
		req, err = createApprovalTx(tx, ApprovalKindMemberRename, from, "",
			string(key), []task.SensitiveAction{task.SensitiveSecretsPermissions},
			fmt.Sprintf("rename member %s -> %s: %s", from, to, reason), actor, now)
		return err
	})
	return req, err
}

// RenameResult reports one executed rename.
type RenameResult struct {
	Member              Member
	OldName             string
	OldFingerprint      string
	NewFingerprint      string
	ApprovalID          string
	RevokedInvites      int
	SupersededApprovals int
}

// ExecuteMemberRename spends an approved rename approval once and
// moves the member in one transaction. State is re-validated
// before the approval is consumed, so a stale approval (name
// taken meanwhile, member revoked) does not accept without burning it.
func (s *Store) ExecuteMemberRename(approvalID, actor string, now time.Time) (RenameResult, error) {
	if err := requireNow(now); err != nil {
		return RenameResult{}, err
	}
	var result RenameResult
	err := s.withTxAudited(func(tx *sql.Tx) error {
		req, found, err := getApprovalTx(tx, approvalID)
		if err != nil {
			return err
		}
		if !found || req.Kind != ApprovalKindMemberRename || req.State != ApprovalApproved {
			// Let consumeApprovalTx produce the canonical decline.
			_, err := consumeApprovalTx(tx, approvalID, ApprovalKindMemberRename, now)
			return err
		}
		var key renameKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		member, newFingerprint, err := validateRenameTx(tx, key.From, key.To)
		if err != nil {
			return &rejection{err}
		}
		if _, err := consumeApprovalTx(tx, approvalID, ApprovalKindMemberRename, now); err != nil {
			return err
		}
		result, err = renameMemberTx(tx, member, key.To, newFingerprint,
			actor, key.Reason, approvalID, now)
		return err
	})
	return result, err
}

// renameMemberTx is the rename itself, inside the caller's
// transaction. See the package comment above for what moves and
// what deliberately stays as history.
func renameMemberTx(tx *sql.Tx, member Member, to, newFingerprint, actor, reason, approvalID string, now time.Time) (RenameResult, error) {
	from := member.Name
	result := RenameResult{
		OldName: from, OldFingerprint: member.Fingerprint,
		NewFingerprint: newFingerprint, ApprovalID: approvalID,
	}
	// Live invites bound to either name die with the rename: a
	// secret issued for the old identity, or pre-issued for the
	// new name (the colliding invite this feature replaces),
	// must not join anyone under either name afterwards.
	res, err := tx.Exec(
		`UPDATE invites SET revoked = 1
		 WHERE member IN (?, ?) AND consumed_at IS NULL AND revoked = 0`, from, to)
	if err != nil {
		return result, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		result.RevokedInvites = int(n)
	}
	// Other pending/approved one-shot approvals naming either
	// name (role, invite) are mooted: their action keys bind a
	// name whose meaning just changed. The operator re-requests
	// under the new name. The executing approval is exempt.
	res, err = tx.Exec(
		`UPDATE owner_approvals SET state = ?
		 WHERE subject IN (?, ?) AND state IN (?, ?) AND id != ?`,
		ApprovalSuperseded, from, to, ApprovalPending, ApprovalApproved, approvalID)
	if err != nil {
		return result, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		result.SupersededApprovals = int(n)
	}
	// Per-effect approvals (ADR-0009 phase 3) name the effect,
	// not the member, in subject; the member is bound in the
	// action key. They die with the rename too: after it, the
	// effect row still names the old member and a re-proposal
	// under the new name cannot spend the approval, so leaving
	// it approved would strand it forever. The member
	// re-proposes with a fresh key under the new name.
	res, err = tx.Exec(
		`UPDATE owner_approvals SET state = ?
		 WHERE kind = ? AND state IN (?, ?)
		   AND subject IN (SELECT 'effect:' || seq FROM effects
		                   WHERE from_member = ?)`,
		ApprovalSuperseded, ApprovalKindEffect,
		ApprovalPending, ApprovalApproved, from)
	if err != nil {
		return result, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		result.SupersededApprovals += int(n)
	}
	// Member-scope effect freeze is live state keyed by name in
	// an append-only log: carry it across explicitly, or a
	// rename would silently lift an owner freeze. Mirror the
	// old name's latest action onto the new name when they
	// differ (a stale freeze under the new name from an earlier
	// era must not resurrect either).
	latestFreeze := func(name string) (string, error) {
		var action string
		err := tx.QueryRow(
			`SELECT action FROM effect_freezes
			 WHERE scope = ? AND subject = ? ORDER BY seq DESC LIMIT 1`,
			FreezeScopeMember, name).Scan(&action)
		if err == sql.ErrNoRows {
			return "", nil
		}
		return action, err
	}
	fromFreeze, err := latestFreeze(from)
	if err != nil {
		return result, err
	}
	toFreeze, err := latestFreeze(to)
	if err != nil {
		return result, err
	}
	desiredFreeze := "unfreeze"
	if fromFreeze == "freeze" {
		desiredFreeze = "freeze"
	}
	if desiredFreeze != toFreeze && !(desiredFreeze == "unfreeze" && toFreeze == "") {
		if _, err := tx.Exec(
			`INSERT INTO effect_freezes (scope, subject, action, actor, reason, at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			FreezeScopeMember, to, desiredFreeze, "owner",
			"carried across member rename "+from+" -> "+to+": "+reason,
			nanos(now)); err != nil {
			return result, err
		}
	}
	// Earlier aliases pointing at the old name now point at the
	// final name, so A->B->C routes A straight to C.
	if _, err := tx.Exec(
		`UPDATE member_aliases SET new_name = ?
		 WHERE new_name = ? AND state = ?`, to, from, AliasReserved); err != nil {
		return result, err
	}
	// Reserve the old name. A released row for it (the name was
	// freed, rejoined, and is being renamed away again) is
	// re-reserved with the new target.
	if _, err := tx.Exec(
		`INSERT INTO member_aliases (old_name, new_name, state, renamed_at, released_at, approval_id, reason)
		 VALUES (?, ?, ?, ?, NULL, ?, ?)
		 ON CONFLICT(old_name) DO UPDATE SET
			new_name = excluded.new_name, state = excluded.state,
			renamed_at = excluded.renamed_at, released_at = NULL,
			approval_id = excluded.approval_id, reason = excluded.reason`,
		from, to, AliasReserved, nanos(now), approvalID, reason); err != nil {
		return result, err
	}
	// The roster row: name and fingerprint move; keys, roles,
	// confirmation, skill, presence, and joined_at are untouched.
	if _, err := tx.Exec(
		`UPDATE members SET name = ?, fingerprint = ?, updated_at = ? WHERE name = ?`,
		to, newFingerprint, nanos(now), from); err != nil {
		return result, err
	}
	// Live references. Queue columns are the routing index (wire
	// bytes keep the original names and stay verifiable through
	// the alias path); task/review/artifact/project rows are the
	// current record, not append-only history.
	for _, stmt := range []string{
		`UPDATE dedup SET from_member = ? WHERE from_member = ?`,
		`UPDATE queue SET from_member = ? WHERE from_member = ?`,
		`UPDATE queue SET to_member = ? WHERE to_member = ?`,
		`UPDATE alerts SET member = ? WHERE member = ?`,
		`UPDATE tasks SET assignee = ? WHERE assignee = ?`,
		`UPDATE task_results SET from_member = ? WHERE from_member = ?`,
		`UPDATE review_rounds SET executor = ? WHERE executor = ?`,
		`UPDATE review_rounds SET decided_by = ? WHERE decided_by = ?`,
		`UPDATE review_assignments SET reviewer = ? WHERE reviewer = ?`,
		`UPDATE artifacts SET created_by = ? WHERE created_by = ?`,
		`UPDATE artifact_versions SET submitted_by = ? WHERE submitted_by = ?`,
		`UPDATE artifact_versions SET decided_by = ? WHERE decided_by = ?`,
		`UPDATE projects SET created_by = ? WHERE created_by = ?`,
		`UPDATE project_steps SET member = ? WHERE member = ?`,
		`UPDATE evidence_lifecycle SET held_by = ? WHERE held_by = ?`,
	} {
		if _, err := tx.Exec(stmt, to, from); err != nil {
			return result, err
		}
	}
	// Evidence deletion orders (ADR-0013) are live references:
	// an open order must follow the member or it can never be
	// sent/acked under the new name. The rename target is not on
	// the roster, so an order already under the new name for the
	// same task can only be a blocked unknown-member row for
	// this same person; drop that duplicate and keep the real
	// order (its state/envelope/ack history) under the new name.
	if _, err := tx.Exec(
		`DELETE FROM evidence_deletion_orders
		 WHERE member = ? AND task_id IN
		   (SELECT task_id FROM evidence_deletion_orders WHERE member = ?)`,
		to, from); err != nil {
		return result, err
	}
	if _, err := tx.Exec(
		`UPDATE evidence_deletion_orders SET member = ? WHERE member = ?`,
		to, from); err != nil {
		return result, err
	}
	// Name lists inside JSON columns.
	for _, col := range []struct{ table, column, key string }{
		{"tasks", "candidates", "task_id"},
		{"tasks", "excluded", "task_id"},
		{"tasks", "past_assignees", "task_id"},
		{"project_steps", "candidates", "project_id || '/' || step_id"},
	} {
		if err := renameInNameListTx(tx, col.table, col.column, col.key, from, to); err != nil {
			return result, err
		}
	}
	if _, err := appendAuditTx(tx, actor, "member.renamed", to,
		map[string]any{
			"from": from, "to": to,
			"old_fingerprint": member.Fingerprint,
			"new_fingerprint": newFingerprint,
			"confirmed":       member.Confirmed,
			"reason":          reason, "approval_id": approvalID,
			"revoked_invites":      result.RevokedInvites,
			"superseded_approvals": result.SupersededApprovals,
		}, now); err != nil {
		return result, err
	}
	updated, _, err := getMemberTx(tx, to)
	if err != nil {
		return result, err
	}
	result.Member = updated
	return result, nil
}

// renameInNameListTx replaces from with to inside one JSON
// name-list column. keyExpr identifies the row for the UPDATE;
// table/column/keyExpr are literals chosen above, never input.
func renameInNameListTx(tx *sql.Tx, table, column, keyExpr, from, to string) error {
	rows, err := tx.Query(
		`SELECT `+keyExpr+`, `+column+` FROM `+table+
			` WHERE `+column+` LIKE ?`, `%"`+from+`"%`)
	if err != nil {
		return err
	}
	type row struct{ key, raw string }
	var found []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.key, &r.raw); err != nil {
			rows.Close()
			return err
		}
		found = append(found, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range found {
		var names []string
		if err := json.Unmarshal([]byte(r.raw), &names); err != nil {
			return fmt.Errorf("store: %s.%s for %s: %w", table, column, r.key, err)
		}
		changed := false
		for i, name := range names {
			if name == from {
				names[i] = to
				changed = true
			}
		}
		if !changed {
			continue
		}
		raw, err := json.Marshal(names)
		if err != nil {
			return err
		}
		if table == "project_steps" {
			parts := strings.SplitN(r.key, "/", 2)
			if len(parts) != 2 {
				return fmt.Errorf("store: project step key %q", r.key)
			}
			_, err = tx.Exec(
				`UPDATE project_steps SET candidates = ? WHERE project_id = ? AND step_id = ?`,
				string(raw), parts[0], parts[1])
		} else {
			_, err = tx.Exec(
				`UPDATE `+table+` SET `+column+` = ? WHERE task_id = ?`,
				string(raw), r.key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// unackedOldNameMailTx counts unacked queue envelopes that still
// carry the old name on the wire (sealed to it or signed from
// it). Routing columns moved to the new name at rename time, so
// the wire is the record: releasing while these are unacked
// would hand them to whoever joins under the old name next.
func unackedOldNameMailTx(tx *sql.Tx, oldName, newName string) (int, error) {
	rows, err := tx.Query(
		`SELECT wire FROM queue
		 WHERE acked_at IS NULL AND (to_member IN (?, ?) OR from_member IN (?, ?))`,
		oldName, newName, oldName, newName)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var wire []byte
		if err := rows.Scan(&wire); err != nil {
			return 0, err
		}
		env, err := protocol.Decode(wire)
		if err != nil {
			continue
		}
		if env.To == oldName || env.From == oldName {
			count++
		}
	}
	return count, rows.Err()
}

// UnackedOldNameMail reports how many unacked queue envelopes
// still carry a reserved old name; release execution does not accept
// while it is non-zero, and the request warns with the count.
func (s *Store) UnackedOldNameMail(oldName string) (int, error) {
	var count int
	err := s.withTx(func(tx *sql.Tx) error {
		a, err := validateReleaseTx(tx, oldName)
		if err != nil {
			return err
		}
		count, err = unackedOldNameMailTx(tx, oldName, a.NewName)
		return err
	})
	return count, err
}

type releaseKey struct {
	OldName string `json:"old_name"`
	NewName string `json:"new_name"`
	Reason  string `json:"reason"`
}

func validateReleaseTx(tx *sql.Tx, oldName string) (MemberAlias, error) {
	a, reserved, err := reservedAliasTx(tx, oldName)
	if err != nil {
		return MemberAlias{}, err
	}
	if !reserved {
		return MemberAlias{}, fmt.Errorf(
			"store: %q is not a reserved renamed-away name; nothing to release", oldName)
	}
	return a, nil
}

// RequestMemberNameRelease records a pending owner approval to
// free a reserved old name for a fresh join. This is the explicit
// second act the rename deliberately does not perform: until it
// executes, the old name routes to the renamed member and no
// invite/join may claim it.
func (s *Store) RequestMemberNameRelease(oldName, actor, reason string, now time.Time) (ApprovalRequest, error) {
	if err := requireNow(now); err != nil {
		return ApprovalRequest{}, err
	}
	if strings.TrimSpace(actor) == "" || strings.TrimSpace(reason) == "" || len(reason) > 512 {
		return ApprovalRequest{}, fmt.Errorf("store: name release request requires actor and reason")
	}
	var req ApprovalRequest
	err := s.withTxAudited(func(tx *sql.Tx) error {
		a, err := validateReleaseTx(tx, oldName)
		if err != nil {
			return &rejection{err}
		}
		unacked, err := unackedOldNameMailTx(tx, oldName, a.NewName)
		if err != nil {
			return err
		}
		key, _ := json.Marshal(releaseKey{OldName: oldName, NewName: a.NewName, Reason: reason})
		req, err = createApprovalTx(tx, ApprovalKindMemberNameRelease, oldName, "",
			string(key), []task.SensitiveAction{task.SensitiveSecretsPermissions},
			fmt.Sprintf("release renamed-away name %s (now %s) for a fresh join: %s; WARNING: %d unacked queue envelope(s) still carry %s — drain them first, execution does not accept until they are acked, and after a fresh join late mail under %s belongs to the new holder",
				oldName, a.NewName, reason, unacked, oldName, oldName), actor, now)
		return err
	})
	return req, err
}

// ExecuteMemberNameRelease spends an approved release approval
// once: the alias row stays as history, state=released, and the
// name may be invited/joined again. Execution does not accept (without
// burning the approval) while unacked queue envelopes still
// carry the old name — after a new join claims the name, such
// mail would be the new holder's.
func (s *Store) ExecuteMemberNameRelease(approvalID, actor string, now time.Time) (MemberAlias, error) {
	if err := requireNow(now); err != nil {
		return MemberAlias{}, err
	}
	var released MemberAlias
	err := s.withTxAudited(func(tx *sql.Tx) error {
		req, found, err := getApprovalTx(tx, approvalID)
		if err != nil {
			return err
		}
		if !found || req.Kind != ApprovalKindMemberNameRelease || req.State != ApprovalApproved {
			_, err := consumeApprovalTx(tx, approvalID, ApprovalKindMemberNameRelease, now)
			return err
		}
		var key releaseKey
		if err := json.Unmarshal([]byte(req.ActionKey), &key); err != nil {
			return err
		}
		a, err := validateReleaseTx(tx, key.OldName)
		if err != nil {
			return &rejection{err}
		}
		if a.NewName != key.NewName {
			return &rejection{fmt.Errorf(
				"%w: %s now routes to %s, approved release was for %s; request again",
				ErrOwnerGate, key.OldName, a.NewName, key.NewName)}
		}
		unacked, err := unackedOldNameMailTx(tx, key.OldName, key.NewName)
		if err != nil {
			return err
		}
		if unacked > 0 {
			// Decline without burning the approval: drain
			// (member polls/acks under the new name), then
			// execute the same approval.
			return &rejection{fmt.Errorf(
				"store: choosing not to release %q: %d unacked queue envelope(s) still carry the old name; drain them first, then execute this approval again",
				key.OldName, unacked)}
		}
		if _, err := consumeApprovalTx(tx, approvalID, ApprovalKindMemberNameRelease, now); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE member_aliases SET state = ?, released_at = ? WHERE old_name = ?`,
			AliasReleased, nanos(now), key.OldName); err != nil {
			return err
		}
		if _, err := appendAuditTx(tx, actor, "member.name_released", key.OldName,
			map[string]any{"old_name": key.OldName, "new_name": key.NewName,
				"reason": key.Reason, "approval_id": approvalID}, now); err != nil {
			return err
		}
		released, _, err = aliasTx(tx, key.OldName)
		return err
	})
	return released, err
}
